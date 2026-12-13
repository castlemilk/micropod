import Darwin
import Foundation

/// Stat fingerprint captured via `lstat(2)` so unchanged files skip redundant
/// SHA-256 reads during directory walks and FSEvents rescans.
struct FileStatFingerprint: Equatable, Sendable {
    let dev: Int32
    let ino: UInt64
    let size: Int64
    let mtimeSec: Int
    let mtimeNsec: Int
    let ctimeSec: Int
    let ctimeNsec: Int
    let mode: UInt16

    init(_ st: stat) {
        self.dev = st.st_dev
        self.ino = st.st_ino
        self.size = st.st_size
        self.mtimeSec = st.st_mtimespec.tv_sec
        self.mtimeNsec = st.st_mtimespec.tv_nsec
        self.ctimeSec = st.st_ctimespec.tv_sec
        self.ctimeNsec = st.st_ctimespec.tv_nsec
        self.mode = UInt16(st.st_mode & 0o7777)
    }
}

/// Typed entry state last exchanged between a source and view pair.
enum SharedEntryState: Equatable, Sendable {
    case regularFile(hash: ChunkHash, mode: UInt16)
    case symlink(target: String)
    case emptyDirectory(mode: UInt16)
}

/// Deterministic conflict rule when both sides modified a file since the
/// last exchanged baseline.
enum ConflictPolicy: String, Codable, Sendable, Equatable {
    /// The side that fired the current synchronization pass wins (default).
    case originWins
    /// Host source writes win over concurrent view writes.
    case sourceWins
    /// Guest view writes win over concurrent host source writes.
    case viewWins
}

/// Content and metadata last exchanged by a source/view pair. FSEvents can
/// deliver an old notification after the other side has changed; a notification
/// alone does not establish which side contains a new write.
struct SharedViewSync {
    let source: URL
    let view: URL
    var conflictPolicy: ConflictPolicy
    var durableWrites: Bool
    private var exchanged = ExchangedEntries()
    private var sourceStats: [String: FileStatFingerprint] = [:]
    private var viewStats: [String: FileStatFingerprint] = [:]
    private(set) var generation: UInt64 = 0
    private(set) var rescanCount: Int = 0
    private(set) var hashComputations: Int = 0
    private(set) var conflictsResolved: Int = 0
    private(set) var staleGenerationsRejected: Int = 0

    init(
        source: URL,
        view: URL,
        conflictPolicy: ConflictPolicy = .originWins,
        durableWrites: Bool = false
    ) throws {
        self.source = source.resolvingSymlinksInPath().standardizedFileURL
        self.view = view.resolvingSymlinksInPath().standardizedFileURL
        self.conflictPolicy = conflictPolicy
        self.durableWrites = durableWrites
        // The view is the snapshot just cloned. The source can already have
        // changed again before its delayed notification arrives, so seed the
        // exchanged baseline and view stat index from `view` alone.
        for entry in try Self.scanTree(root: self.view, below: self.view) {
            switch entry.kind {
            case .regularFile(let stat):
                let hash = try ChunkHash.computeFile(self.view.appendingPathComponent(entry.relativePath))
                hashComputations += 1
                exchanged[entry.relativePath] = .regularFile(hash: hash, mode: stat.mode)
                viewStats[entry.relativePath] = stat
            case .symlink(let target):
                exchanged[entry.relativePath] = .symlink(target: target)
            case .emptyDirectory(let mode):
                exchanged[entry.relativePath] = .emptyDirectory(mode: mode)
            }
        }
    }

    /// Fence asynchronous or queued synchronization work by generation so stale
    /// work cannot overwrite newer state.
    mutating func synchronize(
        event: FSEvent,
        fromView: Bool,
        expectedGeneration: UInt64
    ) throws -> [String] {
        guard expectedGeneration == generation else {
            staleGenerationsRejected += 1
            return []
        }
        return try synchronize(event: event, fromView: fromView)
    }

    mutating func synchronize(event: FSEvent, fromView: Bool) throws -> [String] {
        let origin = fromView ? view : source
        if event.requiresRootRescan {
            rescanCount += 1
            generation += 1
            return try synchronize(changedPath: origin.path, fromView: fromView, forceSubtreeScan: true)
        }
        if event.requiresSubtreeRescan {
            rescanCount += 1
            generation += 1
            return try synchronize(changedPath: event.path, fromView: fromView, forceSubtreeScan: true)
        }
        return try synchronize(changedPath: event.path, fromView: fromView, forceSubtreeScan: false)
    }

    mutating func synchronize(
        changedPath: String,
        fromView: Bool,
        forceSubtreeScan: Bool = false
    ) throws -> [String] {
        let origin = fromView ? view : source
        let destination = fromView ? source : view
        guard let normalizedPath = Self.normalizeEventPath(changedPath, origin: origin) else {
            return []
        }
        let relative = String(normalizedPath.dropFirst(origin.path.count)).trimmingCharacters(
            in: CharacterSet(charactersIn: "/"))
        if !relative.isEmpty, Self.isIgnoredRelativePath(relative) {
            return []
        }

        let probed = Self.lstatEntry(at: normalizedPath)
        var scannedByPath: [String: ScannedEntry] = [:]
        let names: Set<String>

        if relative.isEmpty {
            let entries = try Self.scanTree(root: origin, below: origin)
            for entry in entries { scannedByPath[entry.relativePath] = entry }
            names = Set(scannedByPath.keys).union(exchanged.paths(below: ""))
        } else if case .directory = probed {
            let entries = try Self.scanTree(
                root: origin, below: URL(fileURLWithPath: normalizedPath, isDirectory: true))
            for entry in entries { scannedByPath[entry.relativePath] = entry }
            names = Set(scannedByPath.keys).union(exchanged.paths(below: relative, includingSelf: true))
        } else if probed == nil {
            names = exchanged.paths(below: relative, includingSelf: true)
        } else if forceSubtreeScan {
            if let single = try Self.probeSingle(root: origin, relative: relative, path: normalizedPath) {
                scannedByPath[relative] = single
            }
            names = Set(scannedByPath.keys).union(exchanged.paths(below: relative, includingSelf: true))
        } else {
            if let single = try Self.probeSingle(root: origin, relative: relative, path: normalizedPath) {
                scannedByPath[relative] = single
            }
            // If a single file was replaced by a symlink or vice versa, or if an
            // ancestor empty-directory entry now has a child, drop the stale
            // ancestor empty-directory marker too.
            var candidates: Set<String> = [relative]
            var ancestor = Self.parentPath(of: relative)
            while !ancestor.isEmpty {
                if case .emptyDirectory = exchanged[ancestor] {
                    candidates.insert(ancestor)
                }
                ancestor = Self.parentPath(of: ancestor)
            }
            names = candidates
        }

        var propagated: [String] = []
        var removedFileParents: Set<String> = []
        for name in names.sorted() {
            if Self.isIgnoredRelativePath(name) { continue }
            let input = origin.appendingPathComponent(name)
            let output = destination.appendingPathComponent(name)
            let scanned = scannedByPath[name]
            let previous = exchanged[name]

            guard let scanned else {
                guard previous != nil else { continue }
                // If an empty-directory marker is no longer empty on origin
                // (a child file/dir now exists inside it), drop only the marker
                // without deleting the directory on destination.
                if case .emptyDirectory = previous,
                    case .directory = Self.lstatEntry(at: input.path)
                {
                    exchanged[name] = nil
                    continue
                }
                try Self.removeEntryIfPresent(at: output)
                exchanged[name] = nil
                sourceStats.removeValue(forKey: name)
                viewStats.removeValue(forKey: name)
                if case .regularFile = previous {
                    removedFileParents.insert(Self.parentPath(of: name))
                } else if case .symlink = previous {
                    removedFileParents.insert(Self.parentPath(of: name))
                }
                propagated.append(name)
                continue
            }

            switch scanned.kind {
            case .regularFile(let stat):
                let cachedSideStat = fromView ? viewStats[name] : sourceStats[name]
                if case .regularFile(_, let oldMode) = previous,
                    cachedSideStat == stat,
                    oldMode == stat.mode
                {
                    continue
                }
                let hash = try ChunkHash.computeFile(input)
                hashComputations += 1
                if case .regularFile(let oldHash, let oldMode) = previous, hash == oldHash {
                    if oldMode == stat.mode {
                        if fromView {
                            viewStats[name] = stat
                        } else {
                            sourceStats[name] = stat
                        }
                        continue
                    }
                    // Mode-only change (e.g., chmod +x) with identical bytes.
                    try Self.applyModeOrReplace(from: input, to: output, mode: stat.mode)
                    exchanged[name] = .regularFile(hash: oldHash, mode: stat.mode)
                    recordStats(for: name, originPath: input.path, destinationPath: output.path, fromView: fromView)
                    propagated.append(name)
                    continue
                }
                // If both sides diverged from the last exchanged baseline, apply
                // the explicit conflict resolution policy instead of blindly
                // clobbering the preferred side.
                if conflictPolicy != .originWins,
                    case .regularFile(let baseHash, _) = previous,
                    case .regularFile = Self.lstatEntry(at: output.path),
                    let destHash = try? ChunkHash.computeFile(output),
                    destHash != baseHash,
                    destHash != hash
                {
                    let destinationWins =
                        (conflictPolicy == .sourceWins && fromView)
                        || (conflictPolicy == .viewWins && !fromView)
                    if destinationWins {
                        conflictsResolved += 1
                        continue
                    }
                    conflictsResolved += 1
                }
                // If the destination currently holds a non-regular entry (e.g.,
                // directory or symlink), remove it before promoting the file.
                if case .directory = Self.lstatEntry(at: output.path) {
                    try FileManager.default.removeItem(at: output)
                }
                let copiedHash = try Self.replaceFile(
                    from: input, to: output, mode: stat.mode, durable: durableWrites)
                exchanged[name] = .regularFile(hash: copiedHash, mode: stat.mode)
                recordStats(for: name, originPath: input.path, destinationPath: output.path, fromView: fromView)
                propagated.append(name)

            case .symlink(let target):
                if case .symlink(let oldTarget) = previous, oldTarget == target {
                    continue
                }
                try Self.replaceSymlink(target: target, to: output)
                exchanged[name] = .symlink(target: target)
                sourceStats.removeValue(forKey: name)
                viewStats.removeValue(forKey: name)
                propagated.append(name)

            case .emptyDirectory(let mode):
                if case .emptyDirectory(let oldMode) = previous, oldMode == mode {
                    continue
                }
                try Self.ensureDirectory(at: output, mode: mode)
                exchanged[name] = .emptyDirectory(mode: mode)
                sourceStats.removeValue(forKey: name)
                viewStats.removeValue(forKey: name)
                propagated.append(name)
            }
        }

        // Prune directories on destination that were deleted on origin when all
        // of their tracked descendants were removed.
        for parent in removedFileParents.sorted(by: { $0.count > $1.count }) {
            var cursor = parent
            while !cursor.isEmpty {
                let originDir = origin.appendingPathComponent(cursor)
                let destDir = destination.appendingPathComponent(cursor)
                if Self.lstatEntry(at: originDir.path) == nil,
                    case .directory = Self.lstatEntry(at: destDir.path),
                    ((try? FileManager.default.contentsOfDirectory(atPath: destDir.path)) ?? []).isEmpty
                {
                    try? FileManager.default.removeItem(at: destDir)
                }
                cursor = Self.parentPath(of: cursor)
            }
        }

        if !propagated.isEmpty {
            generation += 1
        }
        return propagated
    }

    private mutating func recordStats(
        for relative: String,
        originPath: String,
        destinationPath: String,
        fromView: Bool
    ) {
        if case .regularFile(let originStat) = Self.lstatEntry(at: originPath) {
            if fromView { viewStats[relative] = originStat } else { sourceStats[relative] = originStat }
        }
        if case .regularFile(let destStat) = Self.lstatEntry(at: destinationPath) {
            if fromView { sourceStats[relative] = destStat } else { viewStats[relative] = destStat }
        }
    }

    /// Filter macOS/internal metadata noise while preserving legitimate project
    /// dotfiles (`.env`, `.gitignore`, `.npmrc`, `.github/...`).
    static func isIgnoredRelativePath(_ relative: String) -> Bool {
        for component in relative.split(separator: "/") {
            if isIgnoredComponent(component) { return true }
        }
        return false
    }

    static func isIgnoredComponent(_ component: Substring) -> Bool {
        if component == ".DS_Store"
            || component == ".Spotlight-V100"
            || component == ".fseventsd"
            || component == ".Trashes"
            || component == ".TemporaryItems"
        {
            return true
        }
        if component.hasPrefix("._")
            || component.hasPrefix(".sharedfs-")
            || component.hasPrefix(".sharedview-staging-")
        {
            return true
        }
        if component.contains(".sb-")
            || component.contains(".clone-")
            || component.contains(".copy-")
        {
            return true
        }
        return false
    }

    private enum LstatKind {
        case regularFile(FileStatFingerprint)
        case symlink
        case directory(UInt16)
        case other
    }

    private static func lstatEntry(at path: String) -> LstatKind? {
        var st = stat()
        guard lstat(path, &st) == 0 else { return nil }
        let fileType = st.st_mode & S_IFMT
        switch fileType {
        case S_IFREG:
            return .regularFile(FileStatFingerprint(st))
        case S_IFLNK:
            return .symlink
        case S_IFDIR:
            return .directory(UInt16(st.st_mode & 0o7777))
        default:
            return .other
        }
    }

    private static func readSymlinkTarget(at path: String) throws -> String {
        var buffer = [CChar](repeating: 0, count: Int(PATH_MAX) + 1)
        let length = readlink(path, &buffer, Int(PATH_MAX))
        guard length >= 0 else {
            throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
        }
        return String(decoding: buffer.prefix(length).map { UInt8(bitPattern: $0) }, as: UTF8.self)
    }

    private struct ScannedEntry {
        enum Kind {
            case regularFile(FileStatFingerprint)
            case symlink(target: String)
            case emptyDirectory(mode: UInt16)
        }
        let relativePath: String
        let kind: Kind
    }

    private static func probeSingle(root: URL, relative: String, path: String) throws -> ScannedEntry? {
        guard let kind = lstatEntry(at: path) else { return nil }
        switch kind {
        case .regularFile(let stat):
            return ScannedEntry(relativePath: relative, kind: .regularFile(stat))
        case .symlink:
            let target = try readSymlinkTarget(at: path)
            return ScannedEntry(relativePath: relative, kind: .symlink(target: target))
        case .directory(let mode):
            let children = try FileManager.default.contentsOfDirectory(atPath: path)
                .filter { !isIgnoredComponent(Substring($0)) }
            if children.isEmpty {
                return ScannedEntry(relativePath: relative, kind: .emptyDirectory(mode: mode))
            }
            return nil
        case .other:
            return nil
        }
    }

    private static func scanTree(root: URL, below directory: URL) throws -> [ScannedEntry] {
        var results: [ScannedEntry] = []
        try walkDirectory(root: root, directory: directory, results: &results)
        return results
    }

    @discardableResult
    private static func walkDirectory(
        root: URL,
        directory: URL,
        results: inout [ScannedEntry]
    ) throws -> Bool {
        let items: [String]
        do {
            items = try FileManager.default.contentsOfDirectory(atPath: directory.path)
        } catch {
            throw error
        }
        var hasNonIgnoredChildren = false
        for name in items {
            if isIgnoredComponent(Substring(name)) { continue }
            let childURL = directory.appendingPathComponent(name)
            guard let kind = lstatEntry(at: childURL.path) else { continue }
            let rel = relativePath(from: root, to: childURL)
            switch kind {
            case .regularFile(let stat):
                hasNonIgnoredChildren = true
                results.append(ScannedEntry(relativePath: rel, kind: .regularFile(stat)))
            case .symlink:
                hasNonIgnoredChildren = true
                let target = try readSymlinkTarget(at: childURL.path)
                results.append(ScannedEntry(relativePath: rel, kind: .symlink(target: target)))
            case .directory(let mode):
                hasNonIgnoredChildren = true
                let childHasEntries = try walkDirectory(root: root, directory: childURL, results: &results)
                if !childHasEntries {
                    results.append(ScannedEntry(relativePath: rel, kind: .emptyDirectory(mode: mode)))
                }
            case .other:
                continue
            }
        }
        return hasNonIgnoredChildren
    }

    /// Normalize an incoming event path against `origin` without dereferencing
    /// a leaf symlink inside `origin`.
    private static func normalizeEventPath(_ changedPath: String, origin: URL) -> String? {
        let standardized = URL(fileURLWithPath: changedPath).standardizedFileURL.path
        if standardized == origin.path || standardized.hasPrefix(origin.path + "/") {
            return standardized
        }
        // Resolve ancestor symlinks (e.g. /var -> /private/var) while keeping
        // the leaf name intact so symlinks inside `origin` are not dereferenced.
        let url = URL(fileURLWithPath: changedPath)
        let resolvedParent = url.deletingLastPathComponent().resolvingSymlinksInPath().standardizedFileURL
        let reconstructed = resolvedParent.appendingPathComponent(url.lastPathComponent).path
        if reconstructed == origin.path || reconstructed.hasPrefix(origin.path + "/") {
            return reconstructed
        }
        let fullyResolved = url.resolvingSymlinksInPath().standardizedFileURL.path
        if fullyResolved == origin.path || fullyResolved.hasPrefix(origin.path + "/") {
            return fullyResolved
        }
        return nil
    }

    private static func applyModeOrReplace(from input: URL, to output: URL, mode: UInt16) throws {
        if case .regularFile = lstatEntry(at: output.path) {
            guard chmod(output.path, mode_t(mode)) == 0 else {
                throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
            }
            return
        }
        _ = try replaceFile(from: input, to: output, mode: mode)
    }

    private static func replaceFile(
        from input: URL, to output: URL, mode: UInt16, durable: Bool = false
    ) throws -> ChunkHash {
        let parent = output.deletingLastPathComponent()
        try FileManager.default.createDirectory(at: parent, withIntermediateDirectories: true)
        let staging = parent.appendingPathComponent(".sharedfs-" + UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: staging) }
        if !SharedFileCopyDriver.system.cloneFile(input, staging) {
            try boundedMetadataPreservingCopy(from: input, to: staging, durable: durable)
        }
        _ = chmod(staging.path, mode_t(mode))
        if durable {
            syncFileOrDirectory(staging)
        }
        // Hash the actual snapshot, so its echo cannot overwrite a newer
        // source write that happens while the snapshot is being copied.
        let hash = try ChunkHash.computeFile(staging)
        guard rename(staging.path, output.path) == 0 else {
            throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
        }
        if durable {
            syncFileOrDirectory(parent)
        }
        return hash
    }

    private static func replaceSymlink(target: String, to output: URL) throws {
        let parent = output.deletingLastPathComponent()
        try FileManager.default.createDirectory(at: parent, withIntermediateDirectories: true)
        if case .directory = lstatEntry(at: output.path) {
            try FileManager.default.removeItem(at: output)
        }
        let staging = parent.appendingPathComponent(".sharedfs-" + UUID().uuidString)
        defer { _ = unlink(staging.path) }
        guard symlink(target, staging.path) == 0 else {
            throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
        }
        guard rename(staging.path, output.path) == 0 else {
            throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
        }
    }

    private static func ensureDirectory(at output: URL, mode: UInt16) throws {
        if let existing = lstatEntry(at: output.path) {
            switch existing {
            case .directory:
                guard chmod(output.path, mode_t(mode)) == 0 else {
                    throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
                }
                return
            case .regularFile, .symlink, .other:
                try FileManager.default.removeItem(at: output)
            }
        }
        try FileManager.default.createDirectory(at: output, withIntermediateDirectories: true)
        _ = chmod(output.path, mode_t(mode))
    }

    private static func removeEntryIfPresent(at output: URL) throws {
        guard let existing = lstatEntry(at: output.path) else { return }
        switch existing {
        case .symlink, .regularFile, .other:
            if unlink(output.path) != 0, errno != ENOENT {
                throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
            }
        case .directory:
            try FileManager.default.removeItem(at: output)
        }
    }

    private static func parentPath(of path: String) -> String {
        guard let slash = path.lastIndex(of: "/") else { return "" }
        return String(path[..<slash])
    }
}

/// FSEvents can report a directory after its entries are already gone. Keep the
/// paths that were last exchanged so deletion discovery only visits that
/// directory's subtree.
private struct ExchangedEntries {
    private var entries: [String: SharedEntryState] = [:]
    private var children: [String: Set<String>] = [:]

    subscript(path: String) -> SharedEntryState? {
        get { entries[path] }
        set {
            var child = path
            if let newValue {
                guard entries.updateValue(newValue, forKey: path) == nil else { return }
                while !child.isEmpty {
                    let parent = Self.parent(of: child)
                    guard children[parent, default: []].insert(child).inserted else { return }
                    child = parent
                }
            } else {
                entries.removeValue(forKey: path)
                while !child.isEmpty && children[child] == nil && entries[child] == nil {
                    let parent = Self.parent(of: child)
                    children[parent]?.remove(child)
                    if children[parent]?.isEmpty == true { children[parent] = nil }
                    child = parent
                }
            }
        }
    }

    func paths(below directory: String, includingSelf: Bool = false) -> Set<String> {
        if directory.isEmpty { return Set(entries.keys) }
        var paths: Set<String> = includingSelf && entries[directory] != nil ? [directory] : []
        var pending = Array(children[directory] ?? [])
        while let path = pending.popLast() {
            if entries[path] != nil { paths.insert(path) }
            if let nested = children[path] { pending.append(contentsOf: nested) }
        }
        return paths
    }

    private static func parent(of path: String) -> String {
        guard let slash = path.lastIndex(of: "/") else { return "" }
        return String(path[..<slash])
    }
}
