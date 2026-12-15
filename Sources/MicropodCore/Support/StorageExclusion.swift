import Foundation

/// Minimizes macOS Time Machine (`backupd`), local APFS Time Machine snapshot
/// pinning, and Spotlight (`mds_stores`) overhead on Micropod's VM disk images,
/// sparse caches, container layers, and APFS clones.
///
/// Setting `NSURLIsExcludedFromBackupKey` on `~/.micropod/<dir>` and cache
/// directories prevents `backupd` from backing up gigabytes of regenerable VM
/// images AND prevents APFS local Time Machine snapshots from pinning blocks
/// freed by `F_PUNCHHOLE` (`FITRIM`) or deleted APFS clones.
public enum StorageExclusion {
    private static let excludedLock = NSLock()
    private nonisolated(unsafe) static var excludedPaths: Set<String> = []

    /// Marks `url` excluded from Time Machine backups (idempotent, best-effort).
    public static func excludeFromBackup(_ url: URL) {
        var mutable = url
        var values = URLResourceValues()
        values.isExcludedFromBackup = true
        try? mutable.setResourceValues(values)
    }

    /// Like ``excludeFromBackup(_:)``, but skips the `setResourceValues` xattr
    /// syscall when `url` was already marked in this process.
    public static func excludeFromBackupOnce(_ url: URL) {
        let key = url.standardizedFileURL.path
        let shouldRun = excludedLock.withLock { excludedPaths.insert(key).inserted }
        if shouldRun {
            excludeFromBackup(url)
        }
    }

    /// Marks standard bulky Micropod runtime directories under `home` excluded
    /// from Time Machine backups so sparse disks and APFS clones reclaim space
    /// promptly without being pinned by local TM snapshots.
    public static func excludeStandardDirectories(home: URL = URL(fileURLWithPath: NSHomeDirectory())) {
        let fm = FileManager.default
        let micropod = home.appendingPathComponent(".micropod", isDirectory: true)
        if fm.fileExists(atPath: micropod.path) {
            excludeFromBackupOnce(micropod)
        }
        for name in StorageLocation.movedMicropodDirectories {
            let dir = micropod.appendingPathComponent(name, isDirectory: true)
            if fm.fileExists(atPath: dir.path) {
                excludeFromBackupOnce(dir)
            }
        }
        let userMicropod = home.appendingPathComponent("micropod", isDirectory: true)
        if fm.fileExists(atPath: userMicropod.path) {
            excludeFromBackupOnce(userMicropod)
        }
        let shareCache = home.appendingPathComponent("micropod/share-cache", isDirectory: true)
        if fm.fileExists(atPath: shareCache.path) {
            excludeFromBackupOnce(shareCache)
        }
        let clones = VolumeClone.cloneRoot
        if fm.fileExists(atPath: clones.path) {
            excludeFromBackupOnce(clones)
        }
    }

    /// Ensures an HVF machine root and its sparse disk images carry the Time
    /// Machine exclusion attribute so APFS local snapshots do not pin freed
    /// `F_PUNCHHOLE` (`FITRIM`) blocks or trigger `backupd` scans.
    public static func excludeHVFMachine(root: URL, disk: URL, cacheDisk: URL) {
        let fm = FileManager.default
        excludeStandardDirectories()
        for url in [root, disk, cacheDisk] where fm.fileExists(atPath: url.path) {
            excludeFromBackupOnce(url)
        }
    }

    /// Writes `.metadata_never_index` inside `root` when `root` resides on a
    /// dedicated non-internal volume so Spotlight (`mds_stores`) does not crawl
    /// relocated VM images and cache trees. Never writes inside `/` or `$HOME`.
    public static func excludeExternalVolumeFromSpotlight(_ root: URL) {
        guard let vol = StorageLocation.volume(containing: root), !vol.isInternal else { return }
        let marker = root.appendingPathComponent(".metadata_never_index")
        if !FileManager.default.fileExists(atPath: marker.path) {
            FileManager.default.createFile(atPath: marker.path, contents: nil)
        }
    }
}
