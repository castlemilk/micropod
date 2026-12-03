import CPtyShim
import Darwin
import Foundation
import MicropodCore

/// Removes what nothing keeps under `RuntimeHost`: Apple builds and tools
/// that are neither serving, staged, the rollback target nor run by a live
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
    /// The executables live processes of these accounts run (absolute paths).
    /// Throws when that cannot be established; nothing is then removed.
    let liveExecutables: @Sendable ([uid_t]) throws -> [String]

    public init(
        root: URL,
        liveExecutables: @escaping @Sendable ([uid_t]) throws -> [String] = RuntimeHostPruner.processExecutables
    ) {
        self.root = root
        self.liveExecutables = liveExecutables
    }

    public func report(references: RuntimeHostReferences) -> IsolatedRuntimeStorageReport {
        RuntimeHostStorage.inventory(root: root, references: references)
    }

    /// Removes every reclaimable item and returns what remains, with
    /// `removed` listing what went. `uids`' live processes keep whatever they
    /// run from.
    public func prune(references: RuntimeHostReferences, uids: [uid_t]) throws -> IsolatedRuntimeStorageReport {
        guard references.everything == nil else {
            var report = report(references: references)
            report.removed = []
            report.removedBytes = 0
            return report
        }
        var kept = references
        var candidates = RuntimeHostStorage.inventoryItems(root: root, references: kept).items.filter(\.reclaimable)
        guard !candidates.isEmpty else {
            var report = report(references: kept)
            report.removed = []
            report.removedBytes = 0
            return report
        }
        // Asked only when something would go: anything a live process of the
        // dedicated account or its owner runs from stays.
        for path in try liveExecutables(uids) { kept.keep(path: path, under: root, for: "running process") }
        candidates = RuntimeHostStorage.inventoryItems(root: root, references: kept).items.filter(\.reclaimable)
        var removed: [IsolatedRuntimeStorageReport.Item] = []
        var failures: [String] = []
        var touched = Set<String>()
        for item in candidates {
            guard let directory = area(item.kind), Self.safeName(item.name) else { continue }
            do {
                try Self.requireProtected(directory)
                try RuntimeSecureCopy.remove(directory.appendingPathComponent(item.name))
                removed.append(item)
                touched.insert(directory.path)
            } catch {
                failures.append("\(item.name): \(error.localizedDescription)")
            }
        }
        for path in touched { try? RuntimeDurableFile.syncDirectory(URL(fileURLWithPath: path)) }
        var after = report(references: kept)
        after.removed = Array(removed.prefix(RuntimeHostStorage.maximumItems))
        after.removedBytes = removed.reduce(0) { $0 + $1.bytes }
        if removed.count > RuntimeHostStorage.maximumItems { after.truncated = true }
        if !failures.isEmpty {
            after.note = "Could not remove " + failures.prefix(4).joined(separator: "; ")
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

    /// The directory removed from must be a real directory that only this
    /// process's user can change, so no other account can swap an entry
    /// between the inventory and the unlink.
    static func requireProtected(_ directory: URL) throws {
        var info = stat()
        guard lstat(directory.path, &info) == 0, info.st_mode & S_IFMT == S_IFDIR, info.st_uid == geteuid(),
            info.st_mode & 0o022 == 0
        else {
            throw MicropodError.message("\(directory.lastPathComponent) is not a protected directory")
        }
    }

    /// The executable of every live process of `uids`. A process whose path
    /// cannot be read and that has not exited makes the answer unknown.
    public static func processExecutables(_ uids: [uid_t]) throws -> [String] {
        var paths: [String] = []
        for uid in Set(uids) {
            var pids = [pid_t](repeating: 0, count: 8192)
            let count = micropod_uid_processes(uid, &pids, Int32(pids.count))
            guard count >= 0, Int(count) < pids.count else {
                throw MicropodError.message("The dedicated runtime's processes could not be listed")
            }
            for pid in pids.prefix(Int(count)) where pid > 0 {
                var buffer = [CChar](repeating: 0, count: 4096)
                let result = micropod_process_path(pid, &buffer, Int32(buffer.count))
                if result == 1 { continue }
                if result != 0 {
                    if let birth = try RuntimeProcessBirth.read(pid), try !birth.hasExited() {
                        throw MicropodError.message("A dedicated runtime process could not be identified")
                    }
                    continue
                }
                paths.append(
                    String(decoding: buffer.prefix(while: { $0 != 0 }).map { UInt8(bitPattern: $0) }, as: UTF8.self))
            }
        }
        return paths
    }
}
