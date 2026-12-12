import Darwin
import Foundation

extension RigUpgradeEngine {
    /// `renamex_np(RENAME_SWAP)` when on the same volume, or a safe copy-stage +
    /// same-directory atomic swap fallback when `first` and `second` span volumes.
    @Sendable public static func swapItems(_ first: URL, _ second: URL) throws {
        if renamex_np(first.path, second.path, UInt32(RENAME_SWAP)) == 0 {
            return
        }
        guard errno == EXDEV || errno == ENOTSUP else {
            throw MicropodError.message(
                "Could not swap \(first.path) with \(second.path): \(String(cString: strerror(errno)))")
        }
        // Cross-volume fallback: stage `first` beside `second`, swap atomically in
        // `second`'s directory, then move the replaced bundle back to `first`.
        let fm = FileManager.default
        let secondParent = second.deletingLastPathComponent()
        let sibling = secondParent.appendingPathComponent(".\(second.lastPathComponent).swap-\(UUID().uuidString)")
        defer { try? fm.removeItem(at: sibling) }
        try fm.copyItem(at: first, to: sibling)
        guard renamex_np(sibling.path, second.path, UInt32(RENAME_SWAP)) == 0 else {
            throw MicropodError.message(
                "Could not swap \(first.path) with \(second.path): \(String(cString: strerror(errno)))")
        }
        let replacedAtFirst = first.deletingLastPathComponent()
            .appendingPathComponent(".\(first.lastPathComponent).prev-\(UUID().uuidString)")
        defer { try? fm.removeItem(at: replacedAtFirst) }
        try fm.copyItem(at: sibling, to: replacedAtFirst)
        try fm.removeItem(at: first)
        try fm.moveItem(at: replacedAtFirst, to: first)
    }

    /// Atomically points `link` at `target` via temp symlink + `rename(2)`.
    public static func atomicSymlinkSwap(target: String, at link: URL) throws {
        let dir = link.deletingLastPathComponent()
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        let tmp = dir.appendingPathComponent(".\(link.lastPathComponent).\(getpid()).\(UUID().uuidString)")
        defer { unlink(tmp.path) }
        guard symlink(target, tmp.path) == 0 else {
            throw MicropodError.message(
                "Could not create symlink \(tmp.path) -> \(target): \(String(cString: strerror(errno)))")
        }
        guard rename(tmp.path, link.path) == 0 else {
            throw MicropodError.message("Could not update symlink \(link.path): \(String(cString: strerror(errno)))")
        }
    }

    /// True when `url` itself is a symbolic link (`lstat` -> `S_IFLNK`).
    public static func isSymbolicLink(_ url: URL) -> Bool {
        var info = stat()
        return lstat(url.path, &info) == 0 && (info.st_mode & S_IFMT == S_IFLNK)
    }

    /// The swap is a rename, so both bundles must share a volume and be writable
    /// (unless `app` is a headless symlink root, which swaps via atomic symlink rename).
    public static func requireAtomicSwap(_ staged: URL, _ app: URL) throws {
        var stagedInfo = stat()
        var appInfo = stat()
        let stagedParent = staged.deletingLastPathComponent().path
        let appParent = app.deletingLastPathComponent().path
        guard stat(stagedParent, &stagedInfo) == 0, stat(appParent, &appInfo) == 0 else {
            throw MicropodError.message("Cannot inspect \(stagedParent) and \(appParent)")
        }
        if isSymbolicLink(app) {
            for path in [appParent, staged.path] {
                var info = stat()
                guard lstat(path, &info) == 0, access(path, W_OK) == 0 else {
                    throw MicropodError.message(
                        "This account cannot replace \(app.path) (\(path) is not writable); run as its owner")
                }
                if path == staged.path {
                    guard info.st_mode & S_IFMT == S_IFDIR, info.st_uid == getuid() else {
                        throw MicropodError.message(
                            "\(path) is not a directory this account owns; reinstall Micropod as this user first")
                    }
                }
            }
            return
        }
        // Check both target parents are writable; cross-volume swaps are handled
        // via same-directory staging in `swapItems`.
        for path in [appParent, stagedParent, app.path, staged.path] {
            var info = stat()
            guard lstat(path, &info) == 0, access(path, W_OK) == 0 else {
                throw MicropodError.message(
                    "This account cannot replace \(app.path) (\(path) is not writable); run as its owner")
            }
        }
    }

    /// Whether a file the upgrade replaces exists. A symbolic link or any
    /// other non-regular file is refused: it could be replaced forward but
    /// its previous bytes could not be restored.
    static func existingRegularFile(_ url: URL) throws -> Bool {
        var info = stat()
        guard lstat(url.path, &info) == 0 else {
            guard errno == ENOENT else {
                throw MicropodError.message("\(url.path) cannot be inspected: \(String(cString: strerror(errno)))")
            }
            return false
        }
        guard info.st_mode & S_IFMT == S_IFREG else {
            throw MicropodError.message(
                "\(url.path) is a symbolic link or not a regular file; replace it with a regular file before upgrading")
        }
        return true
    }

    /// The first program argument of a launch agent.
    static func programPath(_ plist: URL) -> String? {
        guard let data = FileManager.default.contents(atPath: plist.path),
            let value = try? PropertyListSerialization.propertyList(from: data, format: nil) as? [String: Any]
        else { return nil }
        return (value["ProgramArguments"] as? [String])?.first ?? value["Program"] as? String
    }

    static func digest(_ path: String) -> String? {
        var info = stat()
        guard lstat(path, &info) == 0, info.st_mode & S_IFMT == S_IFREG else { return nil }
        return try? UpdateServiceWitness.digest(URL(fileURLWithPath: path))
    }

    /// Copies `source` over `installed` through a temporary file in the same
    /// directory, fsynced, so a reader sees the old or the new bytes.
    static func install(_ source: URL, at installed: URL, mode: UInt16) throws {
        let fm = FileManager.default
        let directory = installed.deletingLastPathComponent()
        try fm.createDirectory(at: directory, withIntermediateDirectories: true)
        let temporary = directory.appendingPathComponent(".rig-upgrade-" + UUID().uuidString)
        defer { try? fm.removeItem(at: temporary) }
        try fm.copyItem(at: source, to: temporary)
        guard chmod(temporary.path, mode_t(mode)) == 0 else {
            throw MicropodError.message("Cannot set the mode of \(installed.path)")
        }
        let synced: Bool
        if RuntimeDurableFile.skipFsync {
            synced = true
        } else {
            let fd = open(temporary.path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW)
            guard fd >= 0 else { throw MicropodError.message("Cannot open \(temporary.path)") }
            synced = fsync(fd) == 0
            close(fd)
        }
        guard synced, rename(temporary.path, installed.path) == 0 else {
            throw MicropodError.message("Cannot install \(installed.path): \(String(cString: strerror(errno)))")
        }
        try RuntimeDurableFile.syncDirectory(directory)
    }

    /// Records one file replacement and saves the installed file's bytes in
    /// the operation directory. New bytes are either `source` or `bytes`.
    func replacement(
        installed: URL, source: URL? = nil, bytes: Data? = nil, in directory: URL, mode: UInt16
    ) throws -> RigFileReplacement {
        let fm = FileManager.default
        let name = installed.lastPathComponent
        let replacement: URL
        if let source {
            replacement = source
        } else {
            replacement = directory.appendingPathComponent("new/" + name)
            try? fm.removeItem(at: replacement)
            guard
                fm.createFile(
                    atPath: replacement.path, contents: bytes ?? Data(), attributes: [.posixPermissions: 0o600])
            else { throw MicropodError.message("Cannot write \(replacement.path)") }
        }
        guard let replacementSHA256 = Self.digest(replacement.path) else {
            throw MicropodError.message("\(replacement.path) is not readable")
        }
        var backup: URL?
        var backupSHA256: String?
        if try Self.existingRegularFile(installed) {
            let saved = directory.appendingPathComponent("previous/" + name)
            try? fm.removeItem(at: saved)
            try fm.copyItem(at: installed, to: saved)
            backup = saved
            backupSHA256 = Self.digest(saved.path)
        }
        let attributes = try? fm.attributesOfItem(atPath: installed.path)
        let previousMode = (attributes?[.posixPermissions] as? NSNumber)?.uint16Value
        return RigFileReplacement(
            installed: installed.path, backup: backup?.path, backupSHA256: backupSHA256,
            replacement: replacement.path, replacementSHA256: replacementSHA256, mode: previousMode ?? mode)
    }

    /// A copy of the target outside the replaceable app, named as the app
    /// names its own payloads (`<build>-<executable sha256>`).
    func ensurePayload(_ target: RigBundleIdentity, from staged: URL) throws -> URL {
        let fm = FileManager.default
        let directory = layout.payloadsRoot.appendingPathComponent(target.build + "-" + target.executableSHA256)
        let payload = directory.appendingPathComponent("Micropod.app")
        if fm.fileExists(atPath: payload.path) {
            guard target.matches(payload) else {
                throw MicropodError.message("\(payload.path) exists but is not \(target.version); it was left alone")
            }
            try environment.verifier.verifyApp(payload)
            return payload
        }
        try fm.createDirectory(at: directory, withIntermediateDirectories: true)
        let partial = directory.appendingPathComponent(".staged-" + UUID().uuidString + ".app")
        defer { try? fm.removeItem(at: partial) }
        try fm.copyItem(at: staged, to: partial)
        guard target.matches(partial) else { throw MicropodError.message("The \(target.version) payload copy differs") }
        try environment.verifier.verifyApp(partial)
        try fm.moveItem(at: partial, to: payload)
        return payload
    }

    /// The swapped-out app becomes the kept previous release.
    func keepPrevious(_ journal: RigUpgradeJournal) -> [String] {
        // Headless symlink installs point directly at the staged release directory,
        // so the staged bundle IS the live bundle and must stay in place.
        if journal.appIsSymlink {
            return ["Headless symlink \(journal.appPath) now points to \(journal.stagedBundle)."]
        }
        let fm = FileManager.default
        let staged = URL(fileURLWithPath: journal.stagedBundle)
        let previous = URL(fileURLWithPath: journal.previousBundle)
        var notes: [String] = []
        if journal.source.matches(staged) {
            do {
                if fm.fileExists(atPath: previous.path) { try fm.removeItem(at: previous) }
                try fm.createDirectory(at: previous.deletingLastPathComponent(), withIntermediateDirectories: true)
                try fm.moveItem(at: staged, to: previous)
                notes.append("The previous \(journal.source.version) app is kept at \(previous.path).")
            } catch {
                notes.append("The previous app stays at \(staged.path): \(Self.describe(error))")
            }
        }
        let stagedDirectory = staged.deletingLastPathComponent()
        try? fm.removeItem(at: stagedDirectory.appendingPathComponent(RigStagedRelease.fileName))
        if (try? fm.contentsOfDirectory(atPath: stagedDirectory.path))?.isEmpty == true {
            try? fm.removeItem(at: stagedDirectory)
        }
        return notes
    }

    /// Keeps the current and previous release directories, payloads and
    /// operation records; never removes a directory a running process uses
    /// or a payload a service record names.
    func collectGarbage(_ journal: RigUpgradeJournal) -> [String] {
        let fm = FileManager.default
        // Listings, the journal and the process table may spell one
        // directory differently (/var and /private/var): decide on names
        // within each root, and compare resolved paths for processes.
        let running = environment.runningExecutables().map { URL(fileURLWithPath: $0).resolvingSymlinksInPath().path }
        func inUse(_ directory: URL) -> Bool {
            let prefix = directory.resolvingSymlinksInPath().path + "/"
            return running.contains { $0.hasPrefix(prefix) }
        }
        func children(_ directory: URL) -> [URL] {
            ((try? fm.contentsOfDirectory(at: directory, includingPropertiesForKeys: [.creationDateKey])) ?? [])
                .filter { !$0.lastPathComponent.hasPrefix(".") }
        }
        var notes: [String] = []
        func remove(_ url: URL, _ what: String) {
            do {
                try fm.removeItem(at: url)
                notes.append("Removed \(what) \(url.lastPathComponent).")
            } catch { notes.append("Could not remove \(url.path): \(Self.describe(error))") }
        }

        let previousRelease = URL(fileURLWithPath: journal.previousBundle).deletingLastPathComponent().lastPathComponent
        // When the previous app could not be moved, its only copy is still
        // in the staged directory. For headless symlink installs, `stagedRelease`
        // IS the live release and `previousSymlinkTarget`'s directory is previous.
        let stagedRelease = URL(fileURLWithPath: journal.stagedBundle).deletingLastPathComponent().lastPathComponent
        let previousSymlinkRelease = journal.previousSymlinkTarget.map {
            URL(fileURLWithPath: $0).deletingLastPathComponent().lastPathComponent
        }
        let previousStayed = journal.source.matches(URL(fileURLWithPath: journal.stagedBundle))
        for directory in children(layout.releasesRoot) {
            if directory.lastPathComponent == previousRelease { continue }
            if journal.appIsSymlink,
                directory.lastPathComponent == stagedRelease
                    || directory.lastPathComponent == previousSymlinkRelease
            {
                continue
            }
            if previousStayed, directory.lastPathComponent == stagedRelease { continue }
            if let marker = RigStagedRelease.read(directory), marker.isNewer(than: journal.target.version) { continue }
            if inUse(directory) { continue }
            remove(directory, "release")
        }

        var payloads: Set<String> = [
            URL(fileURLWithPath: journal.targetPayload).deletingLastPathComponent().lastPathComponent
        ]
        func keepPayload(of record: RetainedServiceRecord) {
            guard let bundle = ComponentProbe.enclosingBundle(of: URL(fileURLWithPath: record.executable)) else {
                return
            }
            payloads.insert(bundle.deletingLastPathComponent().lastPathComponent)
        }
        for id in RetainedServiceLaunchAgent.ids {
            let url = RetainedServiceLaunchAgent.recordURL(id, servicesRoot: layout.servicesRoot)
            if let record = try? RetainedServiceLaunchAgent.readRecord(url) { keepPayload(of: record) }
        }
        for file in journal.files where file.installed.hasPrefix(layout.servicesRoot.path + "/") {
            if let backup = file.backup,
                let record = try? RetainedServiceLaunchAgent.readRecord(URL(fileURLWithPath: backup))
            {
                keepPayload(of: record)
            }
        }
        for directory in children(layout.payloadsRoot) {
            if payloads.contains(directory.lastPathComponent) || inUse(directory) { continue }
            remove(directory, "service payload")
        }

        let operations = children(layout.operationsRoot).sorted {
            let a = (try? $0.resourceValues(forKeys: [.creationDateKey]).creationDate) ?? .distantPast
            let b = (try? $1.resourceValues(forKeys: [.creationDateKey]).creationDate) ?? .distantPast
            return a > b
        }
        var keptOther = false
        for directory in operations {
            if directory.lastPathComponent == journal.operation.uuidString || inUse(directory) { continue }
            if !keptOther {
                keptOther = true
                continue
            }
            remove(directory, "upgrade record")
        }
        return notes
    }
}
