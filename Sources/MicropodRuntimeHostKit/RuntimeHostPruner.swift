import CPtyShim
import Darwin
import Foundation
import MicropodCore

/// A file as the kernel identifies it: its device and inode.
public struct RuntimeFileIdentity: Hashable, Sendable {
    public let device: UInt32
    public let inode: UInt64
    public init(device: UInt32, inode: UInt64) {
        self.device = device
        self.inode = inode
    }
    init(_ info: stat) { self.init(device: UInt32(bitPattern: info.st_dev), inode: UInt64(info.st_ino)) }
}

/// What live processes run, as the kernel reports it.
public struct RuntimeHostProcessUse: Sendable, Equatable, ExpressibleByArrayLiteral {
    /// Executable paths the kernel resolved (`proc_pidpath`), and the start
    /// paths (KERN_PROCARGS2) of processes it could not resolve: an item one
    /// lies in is kept. A start path is a hint that only keeps more.
    public var paths: [String]
    /// Every file mapped by a process whose executable the kernel could not
    /// name (deleted or replaced on disk while it runs), its executable among
    /// them: an item holding one of these files is kept.
    public var files: Set<RuntimeFileIdentity>

    public init(paths: [String] = [], files: Set<RuntimeFileIdentity> = []) {
        self.paths = paths
        self.files = files
    }
    public init(arrayLiteral paths: String...) { self.init(paths: paths) }
}

/// A prune's progress, shared with the controller that answers for it while
/// it runs off the actor. Cancelling stops it after the item it is removing.
public final class RuntimeHostPruneProgress: @unchecked Sendable {
    private let lock = NSLock()
    private var cancelled = false
    private var plan: IsolatedRuntimeStorageReport?
    private var candidates = 0
    private var candidateBytes: Int64 = 0
    private var removed: [IsolatedRuntimeStorageReport.Item] = []
    private var removedBytes: Int64 = 0
    private var failed: [IsolatedRuntimeStorageReport.Failure] = []
    private var outcome: IsolatedRuntimeStorageReport?

    public init() {}

    public func cancel() { lock.withLock { cancelled = true } }
    public var isCancelled: Bool { lock.withLock { cancelled } }
    /// The finished prune's reply; nil while it runs.
    public var result: IsolatedRuntimeStorageReport? { lock.withLock { outcome } }
    public func finish(_ report: IsolatedRuntimeStorageReport) { lock.withLock { outcome = report } }

    func begin(_ plan: IsolatedRuntimeStorageReport, candidates: Int, bytes: Int64) {
        lock.withLock {
            self.plan = plan
            self.candidates = candidates
            candidateBytes = bytes
        }
    }

    func record(removed item: IsolatedRuntimeStorageReport.Item) {
        lock.withLock {
            removed.append(item)
            removedBytes += item.bytes
        }
    }

    func record(failed failure: IsolatedRuntimeStorageReport.Failure) { lock.withLock { failed.append(failure) } }

    /// The reply for a prune still running: what RuntimeHost held when it
    /// began, and what has gone so far.
    public func snapshot() -> IsolatedRuntimeStorageReport {
        lock.withLock {
            var report = plan ?? IsolatedRuntimeStorageReport(items: [], complete: false)
            report.removed = Array(removed.suffix(RuntimeHostStorage.maximumItems))
            report.removedBytes = removedBytes
            report.failed = failed.isEmpty ? nil : Array(failed.prefix(RuntimeHostStorage.maximumFailures))
            report.inProgress = true
            report.note =
                plan == nil
                ? "Pruning: checking what live processes use"
                : "Pruning: removed \(removed.count) of \(candidates) item(s), "
                    + "\(ByteFormat.string(removedBytes)) of \(ByteFormat.string(candidateBytes))"
            return report
        }
    }
}

/// Removes what nothing keeps under `RuntimeHost`: Apple builds and tools
/// that are neither serving, staged, the rollback target nor used by a live
/// process, abandoned staging, and temporary install copies. Package caches,
/// component history and anything it does not recognise are never touched.
///
/// Only the root helper's controller calls it, and only while no runtime
/// operation or component update is in flight
/// (``IsolatedRuntimeHostController``), so nothing it removes can be in the
/// middle of being staged. Removal is ``RuntimeSecureCopy/remove(_:maximumDepth:)``:
/// descriptor-relative, never following a link.
public struct RuntimeHostPruner: Sendable {
    public let root: URL
    /// What live processes of these accounts run. Throws when that cannot
    /// be established; nothing is then removed.
    let liveExecutables: @Sendable ([uid_t]) throws -> RuntimeHostProcessUse

    public init(
        root: URL,
        liveExecutables: @escaping @Sendable ([uid_t]) throws -> RuntimeHostProcessUse = RuntimeHostPruner
            .processExecutables
    ) {
        self.root = root
        self.liveExecutables = liveExecutables
    }

    /// What `references` alone keep: no process is consulted.
    public func report(references: RuntimeHostReferences) -> IsolatedRuntimeStorageReport {
        RuntimeHostStorage.inventory(root: root, references: references)
    }

    /// Exactly what ``prune(references:uids:progress:)`` would remove now:
    /// the same records, the same live processes of `uids`. `blocked` (why
    /// pruning must wait, and the label each item is then kept for) keeps
    /// everything, as a prune then removes nothing.
    public func report(
        references: RuntimeHostReferences, uids: [uid_t], blocked: (label: String, reason: String)? = nil
    ) -> IsolatedRuntimeStorageReport {
        var kept = references
        if kept.everything == nil {
            if let blocked {
                kept.keepEverything(for: "Pruning waits: " + blocked.reason, label: blocked.label)
            } else {
                do { kept = try inUse(references, uids: uids) } catch {
                    kept.keepEverything(
                        for: "Nothing can be pruned now: \(error.localizedDescription)", label: "process unidentified")
                }
            }
        }
        return report(references: kept)
    }

    /// `references` and whatever a live process of `uids` runs or maps.
    /// Throws when a process cannot be placed. Asked only when something
    /// would go.
    func inUse(_ references: RuntimeHostReferences, uids: [uid_t]) throws -> RuntimeHostReferences {
        var kept = references
        let candidates = RuntimeHostStorage.inventoryItems(root: root, references: kept).items.filter(\.reclaimable)
        guard !candidates.isEmpty else { return kept }
        let use = try liveExecutables(uids)
        // The kernel names files by their real path (/private/var, not
        // /var); the inode comparison below does not depend on either.
        let resolved = URL(fileURLWithPath: Self.realPath(root.path) ?? root.path)
        var identities = use.files
        for path in use.paths {
            kept.keep(path: path, under: root, for: "running process")
            if resolved.path != root.standardizedFileURL.path {
                kept.keep(path: path, under: resolved, for: "running process")
            }
            var info = stat()
            if path.hasPrefix("/"), lstat(path, &info) == 0 { identities.insert(RuntimeFileIdentity(info)) }
        }
        // Exact rather than by name: an item holding any file a live process
        // runs or maps stays, wherever the kernel says that file is.
        for item in candidates where kept.reasons(kind: item.kind, name: item.name).isEmpty {
            guard let area = area(item.kind) else { continue }
            let (files, complete) = Self.fileIdentities(area.appendingPathComponent(item.name))
            if !complete {
                kept.keep(kind: item.kind, name: item.name, for: "contents unreadable")
            } else if !files.isDisjoint(with: identities) {
                kept.keep(kind: item.kind, name: item.name, for: "running process")
            }
        }
        return kept
    }

    /// Removes every reclaimable item and returns what remains, with
    /// `removed` listing what went and `failed` what could not go. `uids`'
    /// live processes keep whatever they run or map. Throws, removing
    /// nothing, when those processes cannot be established. Stops after the
    /// current item once `progress` is cancelled.
    public func prune(
        references: RuntimeHostReferences, uids: [uid_t], progress: RuntimeHostPruneProgress = .init()
    ) throws -> IsolatedRuntimeStorageReport {
        guard references.everything == nil else {
            var report = report(references: references)
            report.removed = []
            report.removedBytes = 0
            report.incomplete = true
            return report
        }
        let kept = try inUse(references, uids: uids)
        let before = RuntimeHostStorage.inventoryItems(root: root, references: kept)
        let candidates = before.items.filter(\.reclaimable)
        progress.begin(
            RuntimeHostStorage.bounded(before.items, complete: before.complete), candidates: candidates.count,
            bytes: candidates.reduce(0) { $0 + $1.bytes })
        var removed: [IsolatedRuntimeStorageReport.Item] = []
        var failures: [IsolatedRuntimeStorageReport.Failure] = []
        var touched = Set<String>()
        var stopped = false
        for item in candidates {
            if progress.isCancelled {
                stopped = true
                break
            }
            guard let directory = area(item.kind), Self.safeName(item.name) else { continue }
            do {
                try Self.requireProtected(directory, under: root)
                try RuntimeSecureCopy.remove(directory.appendingPathComponent(item.name))
                removed.append(item)
                progress.record(removed: item)
                touched.insert(directory.path)
            } catch {
                let failure = IsolatedRuntimeStorageReport.Failure(
                    kind: item.kind, name: item.name, error: error.localizedDescription)
                failures.append(failure)
                progress.record(failed: failure)
            }
        }
        for path in touched { try? RuntimeDurableFile.syncDirectory(URL(fileURLWithPath: path)) }
        var after = report(references: kept)
        after.removed = Array(removed.prefix(RuntimeHostStorage.maximumItems))
        after.removedBytes = removed.reduce(0) { $0 + $1.bytes }
        if removed.count > RuntimeHostStorage.maximumItems { after.truncated = true }
        if !failures.isEmpty {
            after.failed = Array(failures.prefix(RuntimeHostStorage.maximumFailures))
            after.note =
                "Could not remove \(failures.count) item(s)"
                + (failures.count > RuntimeHostStorage.maximumFailures
                    ? " (the first \(RuntimeHostStorage.maximumFailures) are listed)" : "")
        }
        if stopped {
            after.incomplete = true
            after.note = [
                after.note,
                "Pruning stopped early for a runtime operation; \(candidates.count - removed.count - failures.count) "
                    + "item(s) were left for the next prune",
            ].compactMap { $0 }.joined(separator: ". ")
        }
        return after
    }

    /// Where an item of `kind` lives; nil for kinds that are never removed.
    private func area(_ kind: String) -> URL? {
        switch kind {
        case IsolatedRuntimeStorageReport.Kind.appleRuntime: RuntimeHostStorage.versions(root)
        case IsolatedRuntimeStorageReport.Kind.tool, IsolatedRuntimeStorageReport.Kind.temporary:
            RuntimeHostStorage.tools(root)
        case IsolatedRuntimeStorageReport.Kind.staging: RuntimeHostStorage.staging(root)
        default: nil
        }
    }

    static func safeName(_ name: String) -> Bool {
        !name.isEmpty && name != "." && name != ".." && !name.contains("/") && !name.contains("\0")
    }

    static func realPath(_ path: String) -> String? {
        guard let resolved = Darwin.realpath(path, nil) else { return nil }
        defer { free(resolved) }
        return String(cString: resolved)
    }

    /// The identity of `url` and of everything below it, by lstat: a link is
    /// itself and never followed. `complete` is false when part of the tree
    /// could not be listed or the walk reached its bound.
    static func fileIdentities(_ url: URL) -> (files: Set<RuntimeFileIdentity>, complete: Bool) {
        var pending = [url.path]
        var files = Set<RuntimeFileIdentity>()
        var visited = 0
        while let path = pending.popLast() {
            visited += 1
            guard visited <= RuntimeHostStorage.maximumEntriesPerItem else { return (files, false) }
            var info = stat()
            guard lstat(path, &info) == 0 else {
                if errno == ENOENT { continue }
                return (files, false)
            }
            files.insert(RuntimeFileIdentity(info))
            guard info.st_mode & S_IFMT == S_IFDIR else { continue }
            guard let names = try? FileManager.default.contentsOfDirectory(atPath: path) else { return (files, false) }
            pending.append(contentsOf: names.map { path + "/" + $0 })
        }
        return (files, true)
    }

    /// The directory removed from, and every directory from `root` down to
    /// it, must be a real directory (not a link) that only this process's
    /// user can change, so no other account can swap an entry between the
    /// inventory and the unlink, and no link redirects the removal.
    static func requireProtected(_ directory: URL, under root: URL) throws {
        let base = root.standardizedFileURL.path
        let target = directory.standardizedFileURL.path
        guard target == base || target.hasPrefix(base + "/") else {
            throw MicropodError.message("\(directory.lastPathComponent) is outside RuntimeHost")
        }
        var path = base
        for component in [""] + target.dropFirst(base.count).split(separator: "/").map(String.init) {
            if !component.isEmpty { path += "/" + component }
            var info = stat()
            guard lstat(path, &info) == 0, info.st_mode & S_IFMT == S_IFDIR, info.st_uid == geteuid(),
                info.st_mode & 0o022 == 0
            else {
                throw MicropodError.message(
                    "\(URL(fileURLWithPath: path).lastPathComponent) is not a protected directory")
            }
        }
    }

    /// What every live process of `uids` runs.
    ///
    /// A process the kernel can name (`proc_pidpath`) gives its executable's
    /// path. One it cannot name, because its executable was deleted or
    /// replaced on disk while it runs (an app updated in place leaves these
    /// behind on every long-running Mac), is placed by the device and inode
    /// of every file it maps, its executable among them: an item holding any
    /// of those files is kept, so the answer is exact, not inferred from a
    /// name. Its KERN_PROCARGS2 start path is added as a hint that can only
    /// keep more.
    ///
    /// Only a process that is still live, has not begun exiting, and whose
    /// mappings cannot be read even after a retry makes the answer unknown
    /// (throws: nothing is removed), whichever of `uids` it runs as. The
    /// owner's processes are not exempt: the owner legitimately runs
    /// `apple/versions/<build>/bin/container` (the managed runtime context),
    /// and a start path outside RuntimeHost proves nothing, as the caller
    /// chose it (a symlink, a relative path) and the process can rewrite it.
    /// A zombie, or a process past P_WEXIT, executes no further file and is
    /// skipped; for root (the helper) the mapping read fails for nothing else.
    public static func processExecutables(_ uids: [uid_t]) throws -> RuntimeHostProcessUse {
        var use = RuntimeHostProcessUse(paths: [])
        for uid in Set(uids) {
            var pids = [pid_t](repeating: 0, count: 8192)
            let count = micropod_uid_processes(uid, &pids, Int32(pids.count))
            guard count >= 0, Int(count) < pids.count else {
                throw MicropodError.message("The processes of uid \(uid) could not be listed")
            }
            for pid in pids.prefix(Int(count)) where pid > 0 {
                var buffer = [CChar](repeating: 0, count: 4096)
                let result = micropod_process_path(pid, &buffer, Int32(buffer.count))
                if result == 1 { continue }
                if result == 0 {
                    use.paths.append(Self.string(buffer))
                    continue
                }
                try place(pid, uid: uid, into: &use)
            }
        }
        return use
    }

    /// A live process whose executable the kernel cannot name: its mapped
    /// files, read while its incarnation is unchanged.
    static func place(_ pid: pid_t, uid: uid_t, into use: inout RuntimeHostProcessUse) throws {
        var hint = [CChar](repeating: 0, count: 4096)
        let started = micropod_process_exec_path(pid, &hint, Int32(hint.count)) == 0 ? Self.string(hint) : nil
        for attempt in 0..<3 {
            if attempt > 0 { usleep(20_000) }
            // Gone, or the pid now names another account's process: the one
            // listed has exited.
            guard let birth = try RuntimeProcessBirth.read(pid), birth.uid == uid else { return }
            if let files = mappedFiles(pid), try !birth.hasExited() {
                use.files.formUnion(files)
                if let started { use.paths.append(started) }
                return
            }
            if try birth.hasExited() || micropod_process_exiting(pid) == 1 { return }
        }
        throw MicropodError.message(
            "Process \(pid) of uid \(uid) (started as \(started ?? "an unreadable path")) could not be identified: "
                + "its executable is no longer on disk and its mappings cannot be read")
    }

    /// The files `pid` maps, or nil when its map cannot be read.
    static func mappedFiles(_ pid: pid_t) -> Set<RuntimeFileIdentity>? {
        for capacity in [4096, 262_144] {
            var devices = [UInt32](repeating: 0, count: capacity)
            var inodes = [UInt64](repeating: 0, count: capacity)
            let count = micropod_process_mapped_files(pid, &devices, &inodes, Int32(capacity))
            if count < 0, errno == EOVERFLOW { continue }
            guard count > 0 else { return nil }
            return Set((0..<Int(count)).map { RuntimeFileIdentity(device: devices[$0], inode: inodes[$0]) })
        }
        return nil
    }

    private static func string(_ buffer: [CChar]) -> String {
        String(decoding: buffer.prefix(while: { $0 != 0 }).map { UInt8(bitPattern: $0) }, as: UTF8.self)
    }
}
