import Foundation

/// Shared model for the content-addressed build-context cache — the
/// virtualFS-backed "cache re-use" half of fast rebuilds.
///
/// Every retained build context is keyed by its content tree-hash
/// (paths + file bytes, mtime-insensitive) and carries a manifest listing
/// every file with its content digest. File digests use the SAME content
/// addressing as the chunk store (`ChunkHash`), so manifests make
/// cross-context sharing visible: two different services built from
/// overlapping trees (same Dockerfile, same go.sum) share file bytes even
/// though their tree-hashes differ. `sharedBytes` quantifies exactly that.
///
/// This file is pure and dependency-free so the shim (read/write), the CLI
/// and the MCP server (read-only scans), and tests all share one definition.
public struct BuildFileEntry: Codable, Sendable, Hashable {
    public var path: String
    public var sha256: String
    public var size: UInt64

    public init(path: String, sha256: String, size: UInt64) {
        self.path = path
        self.sha256 = sha256
        self.size = size
    }
}

public struct BuildManifest: Codable, Sendable {
    public static let currentVersion = 1

    public var version: Int
    public var treeHash: String
    public var files: [BuildFileEntry]
    public var tarBytes: Int
    public var storedAt: Date
    /// A legacy sidecar has no content digest/file-size inventory. Its byte
    /// field cannot establish the per-entry unique-content measurement.
    public var legacyBytes: UInt64?
    /// Path-logical bytes of the retained context tree (sum of all regular
    /// file sizes across paths, without digest deduplication). Authoritative
    /// basis for the retained-context cap across insert, re-store, evict and
    /// restart.
    public var logicalBytes: UInt64?
    /// Observed filesystem allocated bytes at capture time (non-additive
    /// across APFS clones; nil when not measured).
    public var allocatedBytes: UInt64?

    public init(
        treeHash: String, files: [BuildFileEntry], tarBytes: Int, storedAt: Date = Date(),
        legacyBytes: UInt64? = nil, logicalBytes: UInt64? = nil, allocatedBytes: UInt64? = nil
    ) {
        self.version = Self.currentVersion
        self.treeHash = treeHash
        self.files = files
        self.tarBytes = tarBytes
        self.storedAt = storedAt
        self.legacyBytes = legacyBytes
        self.logicalBytes = logicalBytes
        self.allocatedBytes = allocatedBytes
    }

    public var contentBytesKnown: Bool { legacyBytes == nil }

    /// Path-logical bytes across all regular files in the entry (without
    /// digest deduplication). Falls back to summing `files` for manifests
    /// written before `logicalBytes` was persisted.
    public var pathLogicalBytes: UInt64 {
        if let logicalBytes { return logicalBytes }
        guard contentBytesKnown else { return legacyBytes ?? 0 }
        return files.reduce(0) { $0 &+ $1.size }
    }

    /// Single unified byte basis enforced by the build-context cache cap
    /// across insertion, re-store, eviction and restart reconciliation.
    public var capBasisBytes: UInt64 { pathLogicalBytes }

    /// Stored tar payload size (representation bytes, distinct from logical
    /// tree size and filesystem allocation).
    public var representationStoredBytes: UInt64 { UInt64(max(0, tarBytes)) }

    /// Unique content bytes (deduped by digest within the entry).
    public var contentBytes: UInt64 {
        var seen = Set<String>()
        var total: UInt64 = 0
        for file in files where seen.insert(file.sha256).inserted {
            total += file.size
        }
        return total
    }

    /// Explicit alias for per-entry distinct content bytes.
    public var distinctContentBytes: UInt64 { contentBytes }
}

/// Legacy per-entry sidecar (bytes only, no file list). Read for backwards
/// compatibility with caches written before manifests existed.
struct LegacyBuildMeta: Codable {
    var bytes: UInt64
}

public struct BuildCacheStats: Sendable {
    public var entries: Int
    /// Sum of path-logical bytes across retained entries (the unified cap basis).
    public var logicalBytes: UInt64
    /// Sum of known per-entry unique content bytes; partial when legacy entries exist.
    public var contentBytes: UInt64
    /// Global distinct content bytes across all measured entries (each digest counted once).
    public var distinctContentBytes: UInt64
    /// Bytes whose digest appears in two or more measured entries. Reports
    /// matching digests, not proof of physical APFS extent sharing. Legacy
    /// entries cannot contribute to this digest-based observation.
    public var sharedBytes: UInt64
    /// Sum of tar payload sizes recorded for retained entries.
    public var representationStoredBytes: UInt64
    /// Observed filesystem allocated bytes when measured for every entry.
    /// Non-additive across APFS clones and never equated to uniquely reclaimed
    /// disk space; nil whenever any entry lacks an allocation observation.
    public var allocatedBytes: UInt64?
    public var capBytes: UInt64
    public var unknownContentEntries: Int
    /// Entry directories on disk whose manifest/sidecar is missing or unreadable.
    public var staleEntries: Int
    public var contentAccountingComplete: Bool { unknownContentEntries == 0 && staleEntries == 0 }

    public init(
        entries: Int, contentBytes: UInt64, sharedBytes: UInt64, capBytes: UInt64,
        unknownContentEntries: Int = 0, logicalBytes: UInt64? = nil,
        distinctContentBytes: UInt64? = nil, representationStoredBytes: UInt64 = 0,
        allocatedBytes: UInt64? = nil, staleEntries: Int = 0
    ) {
        self.entries = entries
        self.logicalBytes = logicalBytes ?? contentBytes
        self.contentBytes = contentBytes
        self.distinctContentBytes = distinctContentBytes ?? contentBytes
        self.sharedBytes = sharedBytes
        self.representationStoredBytes = representationStoredBytes
        self.allocatedBytes = allocatedBytes
        self.capBytes = capBytes
        self.unknownContentEntries = unknownContentEntries
        self.staleEntries = staleEntries
    }

    public static let empty = BuildCacheStats(
        entries: 0, contentBytes: 0, sharedBytes: 0, capBytes: 0, logicalBytes: 0,
        distinctContentBytes: 0, representationStoredBytes: 0, allocatedBytes: nil, staleEntries: 0)
}

public enum BuildCacheStore {
    /// `~/.micropod/builds/cache` unless `MICROPOD_BUILD_CACHE_DIR` overrides.
    public static func standardRoot() -> URL {
        let env = ProcessInfo.processInfo.environment
        if let custom = env["MICROPOD_BUILD_CACHE_DIR"], !custom.isEmpty {
            return URL(fileURLWithPath: custom, isDirectory: true)
        }
        return FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent(".micropod/builds/cache", isDirectory: true)
    }

    /// Default 5 GiB unless `MICROPOD_BUILD_CACHE_MAX_BYTES` overrides.
    public static func capBytes() -> UInt64 {
        if let raw = ProcessInfo.processInfo.environment["MICROPOD_BUILD_CACHE_MAX_BYTES"],
            let parsed = UInt64(raw)
        {
            return parsed
        }
        return 5 << 30
    }

    public static func disabled() -> Bool {
        ProcessInfo.processInfo.environment["MICROPOD_BUILD_CACHE_DISABLE"] == "1"
    }

    /// Read-only scan of a cache root: manifests (with legacy-meta fallback)
    /// plus aggregate stats. Safe to call concurrently with a live writer —
    /// hidden staging directories are skipped and entries that vanish or fail
    /// to decode mid-scan are surfaced via `staleEntries`.
    public static func scan(root: URL) -> (manifests: [BuildManifest], stats: BuildCacheStats) {
        let names = (try? FileManager.default.contentsOfDirectory(atPath: root.path)) ?? []
        var manifests: [BuildManifest] = []
        var staleEntries = 0
        for name in names where !name.hasPrefix(".") && name.count == 64 {
            let entry = root.appendingPathComponent(name, isDirectory: true)
            if let manifest = readManifest(entry: entry) {
                manifests.append(manifest)
            } else {
                staleEntries += 1
            }
        }
        let logicalBytes = manifests.reduce(0) { $0 &+ $1.capBasisBytes }
        let contentBytes = manifests.reduce(0) { $0 &+ $1.contentBytes }
        let distinctBytes = distinctContentBytes(manifests: manifests)
        let representationBytes = manifests.reduce(0) { $0 &+ $1.representationStoredBytes }
        let allocatedBytes: UInt64? = {
            guard !manifests.isEmpty else { return nil }
            var total: UInt64 = 0
            for manifest in manifests {
                guard let alloc = manifest.allocatedBytes else { return nil }
                total &+= alloc
            }
            return total
        }()
        let stats = BuildCacheStats(
            entries: manifests.count, contentBytes: contentBytes,
            sharedBytes: sharedBytes(manifests: manifests),
            capBytes: capBytes(),
            unknownContentEntries: manifests.filter { !$0.contentBytesKnown }.count,
            logicalBytes: logicalBytes,
            distinctContentBytes: distinctBytes,
            representationStoredBytes: representationBytes,
            allocatedBytes: allocatedBytes,
            staleEntries: staleEntries)
        return (manifests, stats)
    }

    /// Sum of unique file sizes across all measured manifests (each digest
    /// counted at most once globally across contexts).
    public static func distinctContentBytes(manifests: [BuildManifest]) -> UInt64 {
        var seen = Set<String>()
        var total: UInt64 = 0
        for manifest in manifests {
            for file in manifest.files where seen.insert(file.sha256).inserted {
                total &+= file.size
            }
        }
        return total
    }

    /// Authoritative cap basis for one retained entry directory on disk.
    /// Uses the same path-logical basis across insertion, re-store, eviction
    /// and restart reconciliation.
    public static func capBasisBytes(entry: URL) -> UInt64 {
        if let manifest = readManifest(entry: entry) {
            if let logical = manifest.logicalBytes {
                return logical
            }
            if !manifest.files.isEmpty {
                return manifest.pathLogicalBytes
            }
            if let legacy = manifest.legacyBytes {
                return legacy
            }
        }
        return directoryLogicalBytes(entry.appendingPathComponent("context", isDirectory: true))
    }

    /// Sum of logical file sizes of regular files under `root` (excludes sidecars).
    public static func directoryLogicalBytes(_ root: URL) -> UInt64 {
        guard
            let enumerator = FileManager.default.enumerator(
                at: root, includingPropertiesForKeys: [.fileSizeKey, .isRegularFileKey])
        else { return 0 }
        var total: UInt64 = 0
        for case let url as URL in enumerator {
            guard let values = try? url.resourceValues(forKeys: [.fileSizeKey, .isRegularFileKey]),
                values.isRegularFile == true
            else { continue }
            total &+= UInt64(max(0, values.fileSize ?? 0))
        }
        return total
    }

    /// Sum of per-file filesystem allocated bytes under `root`. Non-additive
    /// across APFS clones and never a guarantee of free space returned on unlink.
    public static func directoryAllocatedBytes(_ root: URL) -> UInt64? {
        guard FileManager.default.fileExists(atPath: root.path),
            let enumerator = FileManager.default.enumerator(
                at: root,
                includingPropertiesForKeys: [
                    .totalFileAllocatedSizeKey, .fileAllocatedSizeKey, .isRegularFileKey,
                ])
        else { return nil }
        var total: UInt64 = 0
        for case let url as URL in enumerator {
            guard
                let values = try? url.resourceValues(forKeys: [
                    .totalFileAllocatedSizeKey, .fileAllocatedSizeKey, .isRegularFileKey,
                ]),
                values.isRegularFile == true
            else { continue }
            let alloc = values.totalFileAllocatedSize ?? values.fileAllocatedSize ?? 0
            total &+= UInt64(max(0, alloc))
        }
        return total
    }

    /// Sum of file sizes whose digest occurs in two or more manifests.
    /// Counts each shared digest once (size from its first occurrence).
    public static func sharedBytes(manifests: [BuildManifest]) -> UInt64 {
        var counts: [String: Int] = [:]
        var sizes: [String: UInt64] = [:]
        for manifest in manifests {
            var seenInEntry = Set<String>()
            for file in manifest.files {
                if sizes[file.sha256] == nil { sizes[file.sha256] = file.size }
                if seenInEntry.insert(file.sha256).inserted {
                    counts[file.sha256, default: 0] += 1
                }
            }
        }
        var total: UInt64 = 0
        for (digest, count) in counts where count >= 2 {
            total += sizes[digest] ?? 0
        }
        return total
    }

    // MARK: - Private

    public static func readManifest(entry: URL) -> BuildManifest? {
        let manifestURL = entry.appendingPathComponent("manifest.json")
        if let data = try? Data(contentsOf: manifestURL),
            let manifest = try? JSONDecoder().decode(BuildManifest.self, from: data),
            manifest.version == BuildManifest.currentVersion
        {
            return manifest
        }
        // Legacy sidecar: path-logical bytes known, file list / distinct
        // content unknown (excluded from shared accounting until re-stored).
        let metaURL = entry.appendingPathComponent("meta.json")
        if let data = try? Data(contentsOf: metaURL),
            let meta = try? JSONDecoder().decode(LegacyBuildMeta.self, from: data)
        {
            return BuildManifest(
                treeHash: entry.lastPathComponent, files: [],
                tarBytes: Int(clamping: meta.bytes), storedAt: Date.distantPast,
                legacyBytes: meta.bytes, logicalBytes: meta.bytes)
        }
        return nil
    }
}
