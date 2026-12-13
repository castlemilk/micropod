import CryptoKit
import Darwin
import Foundation

// MARK: - Verifiable Volume Backup & Restore (#171)

/// Consistency guarantee recorded for a volume backup archive.
public enum VolumeBackupConsistencyMode: String, Codable, Sendable, Equatable {
    /// Captured with no active read-write container holding the volume.
    case quiesced
    /// Operator explicitly opted into a live/crash-consistent snapshot via `--allow-live`.
    case allowLive = "allow-live"
}

/// Versioned manifest describing a portable, checksum-verified volume archive.
public struct VolumeBackupManifest: Codable, Sendable, Equatable {
    public static let currentSchema = 1
    public static let minSupportedSchema = 1

    public let schema: Int
    public let minRestoreSchema: Int
    public let volumeName: String
    public let format: String
    public let logicalBytes: UInt64
    public let allocatedBytes: UInt64
    public let sha256: String
    public let posixPermissions: UInt16
    public let consistencyMode: VolumeBackupConsistencyMode
    public let applicationConsistencyNote: String
    public let createdAt: Date

    public init(
        schema: Int = Self.currentSchema,
        minRestoreSchema: Int = Self.currentSchema,
        volumeName: String,
        format: String = "ext4-raw",
        logicalBytes: UInt64,
        allocatedBytes: UInt64,
        sha256: String,
        posixPermissions: UInt16,
        consistencyMode: VolumeBackupConsistencyMode,
        applicationConsistencyNote: String,
        createdAt: Date = Date()
    ) {
        self.schema = schema
        self.minRestoreSchema = minRestoreSchema
        self.volumeName = volumeName
        self.format = format
        self.logicalBytes = logicalBytes
        self.allocatedBytes = allocatedBytes
        self.sha256 = sha256
        self.posixPermissions = posixPermissions
        self.consistencyMode = consistencyMode
        self.applicationConsistencyNote = applicationConsistencyNote
        self.createdAt = Date(timeIntervalSince1970: floor(createdAt.timeIntervalSince1970))
    }

    /// Validates whether this Micropod build can safely restore the manifest.
    public func validateCompatibility(supportedSchema: Int = Self.currentSchema) throws {
        guard schema >= Self.minSupportedSchema else {
            throw MicropodError.message(
                "invalidArgument: unsupported backup schema v\(schema) (minimum supported is v\(Self.minSupportedSchema))"
            )
        }
        guard minRestoreSchema <= supportedSchema else {
            throw MicropodError.message(
                "failedPrecondition: backup schema v\(schema) requires restore schema >= v\(minRestoreSchema), "
                    + "but this Micropod supports up to v\(supportedSchema)")
        }
        guard format == "ext4-raw" else {
            throw MicropodError.message("invalidArgument: unsupported backup format '\(format)'")
        }
        guard sha256.count == 64, sha256.allSatisfy(\.isHexDigit) else {
            throw MicropodError.message("invalidArgument: malformed backup sha256 digest")
        }
    }
}

/// Outcome returned by ``VolumeBackup.verify(backupDir:)``.
public struct VolumeBackupVerification: Codable, Sendable, Equatable {
    public let manifest: VolumeBackupManifest
    public let verifiedBytes: UInt64
    public let actualSHA256: String
    public let backupPath: String

    public init(manifest: VolumeBackupManifest, verifiedBytes: UInt64, actualSHA256: String, backupPath: String) {
        self.manifest = manifest
        self.verifiedBytes = verifiedBytes
        self.actualSHA256 = actualSHA256
        self.backupPath = backupPath
    }
}

/// Portable, streaming, checksum-verified volume backup and atomic restore.
public enum VolumeBackup {
    public static let manifestFilename = "manifest.json"
    public static let imageFilename = "volume.img"
    private static let streamBufferSize = 256 * 1024

    /// Injectable hook used by tests to simulate mid-stream interruption or ENOSPC.
    public typealias WriteChunkHook = @Sendable (_ chunkIndex: Int, _ bytesWritten: UInt64) throws -> Void

    /// Exports a volume backing image into `destinationDir` containing
    /// `volume.img` and `manifest.json`.
    ///
    /// Refuses live writers unless `allowLive == true`. Streams in bounded
    /// 256 KiB chunks, computes SHA-256 on the fly, flushes with
    /// `F_FULLFSYNC` (falling back to `fsync`), and publishes atomically so
    /// interrupted exports leave no half-written archive behind.
    public static func export(
        volumeName: String,
        sourceImage: URL,
        destinationDir: URL,
        activeWriters: [String] = [],
        allowLive: Bool = false,
        writeHook: WriteChunkHook? = nil
    ) throws -> VolumeBackupManifest {
        try VolumeClone.requireSafeVolumeName(volumeName, as: "volume name")
        if !activeWriters.isEmpty && !allowLive {
            let list = activeWriters.sorted().joined(separator: ", ")
            throw VolumeClone.failedPrecondition(
                "volume '\(volumeName)' has active read-write writer(s) (\(list)); "
                    + "stop writers for a quiesced backup or pass --allow-live for a crash-consistent snapshot")
        }

        let srcFD = Darwin.open(sourceImage.path, O_RDONLY | O_CLOEXEC)
        guard srcFD >= 0 else {
            let code = errno
            if code == ENOENT {
                throw VolumeClone.notFound("volume '\(volumeName)' backing image \(sourceImage.path) not found")
            }
            throw MicropodError.message("cannot open volume image \(sourceImage.path): \(describeErrno(code))")
        }
        defer { Darwin.close(srcFD) }

        var st = Darwin.stat()
        guard fstat(srcFD, &st) == 0 else {
            throw MicropodError.message("cannot stat volume image \(sourceImage.path): \(describeErrno(errno))")
        }
        guard (st.st_mode & S_IFMT) == S_IFREG else {
            throw MicropodError.message("invalidArgument: volume image \(sourceImage.path) is not a regular file")
        }

        let logicalBytes = UInt64(max(st.st_size, 0))
        let allocatedBytes = UInt64(max(st.st_blocks, 0)) * 512
        let mode = UInt16(st.st_mode & 0o777)

        let fm = FileManager.default
        try fm.createDirectory(at: destinationDir, withIntermediateDirectories: true)

        let stagedImage = destinationDir.appendingPathComponent(".\(imageFilename).staging-\(UUID().uuidString)")
        let stagedManifest = destinationDir.appendingPathComponent(
            ".\(manifestFilename).staging-\(UUID().uuidString)")
        let finalImage = destinationDir.appendingPathComponent(imageFilename)
        let finalManifest = destinationDir.appendingPathComponent(manifestFilename)

        var published = false
        defer {
            if !published {
                _ = unlink(stagedImage.path)
                _ = unlink(stagedManifest.path)
            }
        }

        let (written, digest) = try streamCopyAndHash(
            fromFD: srcFD, toURL: stagedImage, permissions: mode, writeHook: writeHook)
        guard written == logicalBytes else {
            throw MicropodError.message(
                "failedPrecondition: volume '\(volumeName)' size changed during export "
                    + "(expected \(logicalBytes) bytes, read \(written) bytes)")
        }

        let consistencyMode: VolumeBackupConsistencyMode =
            activeWriters.isEmpty ? .quiesced : .allowLive
        let note =
            consistencyMode == .quiesced
            ? "Quiesced volume image captured with no attached read-write containers."
            : "Crash-consistent live snapshot captured with active writer(s): "
                + "\(activeWriters.sorted().joined(separator: ", "))."

        let manifest = VolumeBackupManifest(
            volumeName: volumeName,
            logicalBytes: logicalBytes,
            allocatedBytes: allocatedBytes,
            sha256: digest,
            posixPermissions: mode,
            consistencyMode: consistencyMode,
            applicationConsistencyNote: note)

        try writeDurableJSON(manifest, to: stagedManifest)

        guard rename(stagedImage.path, finalImage.path) == 0 else {
            throw MicropodError.message("failed to publish backup image: \(describeErrno(errno))")
        }
        guard rename(stagedManifest.path, finalManifest.path) == 0 else {
            throw MicropodError.message("failed to publish backup manifest: \(describeErrno(errno))")
        }
        syncPath(destinationDir)
        published = true
        return manifest
    }

    /// Reads `manifest.json`, validates schema compatibility, and verifies the
    /// full SHA-256 digest and byte length of `volume.img`.
    public static func verify(backupDir: URL) throws -> VolumeBackupVerification {
        let manifestURL = backupDir.appendingPathComponent(manifestFilename)
        let imageURL = backupDir.appendingPathComponent(imageFilename)

        guard FileManager.default.fileExists(atPath: manifestURL.path) else {
            throw VolumeClone.notFound("backup manifest not found at \(manifestURL.path)")
        }
        guard FileManager.default.fileExists(atPath: imageURL.path) else {
            throw VolumeClone.notFound("backup image not found at \(imageURL.path)")
        }

        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        let manifest: VolumeBackupManifest
        do {
            manifest = try decoder.decode(VolumeBackupManifest.self, from: Data(contentsOf: manifestURL))
        } catch {
            throw MicropodError.message("invalidArgument: corrupt backup manifest: \(error)")
        }
        try manifest.validateCompatibility()

        let (actualBytes, actualSHA) = try hashFile(at: imageURL)
        guard actualBytes == manifest.logicalBytes else {
            throw MicropodError.message(
                "failedPrecondition: backup image size mismatch "
                    + "(expected \(manifest.logicalBytes) bytes, got \(actualBytes) bytes)")
        }
        guard actualSHA == manifest.sha256 else {
            throw MicropodError.message(
                "failedPrecondition: backup checksum mismatch "
                    + "(expected \(manifest.sha256), got \(actualSHA))")
        }
        return VolumeBackupVerification(
            manifest: manifest,
            verifiedBytes: actualBytes,
            actualSHA256: actualSHA,
            backupPath: backupDir.path)
    }

    /// Verifies `backupDir` in full before writing, stages verified bytes to a
    /// hidden sibling temp file next to `targetImage`, flushes durably, and
    /// atomically promotes into `targetImage`.
    ///
    /// On any failure (corrupt archive, schema mismatch, write failure, ENOSPC,
    /// or `replaceExisting == false` collision), the staged file is removed and
    /// any pre-existing `targetImage` remains byte-for-byte untouched.
    public static func restore(
        backupDir: URL,
        targetImage: URL,
        replaceExisting: Bool = false,
        activeWriters: [String] = [],
        writeHook: WriteChunkHook? = nil
    ) throws -> VolumeBackupVerification {
        if !activeWriters.isEmpty {
            let list = activeWriters.sorted().joined(separator: ", ")
            throw VolumeClone.failedPrecondition(
                "cannot restore onto active volume with writer(s) (\(list)); stop containers first")
        }

        let verification = try verify(backupDir: backupDir)
        let manifest = verification.manifest
        let parent = targetImage.deletingLastPathComponent()
        try FileManager.default.createDirectory(at: parent, withIntermediateDirectories: true)

        if !replaceExisting && FileManager.default.fileExists(atPath: targetImage.path) {
            throw MicropodError.message(
                "alreadyExists: target image \(targetImage.path) already exists (pass --replace to overwrite)")
        }

        let sourceImage = backupDir.appendingPathComponent(imageFilename)
        let srcFD = Darwin.open(sourceImage.path, O_RDONLY | O_CLOEXEC)
        guard srcFD >= 0 else {
            throw MicropodError.message("cannot open backup image \(sourceImage.path): \(describeErrno(errno))")
        }
        defer { Darwin.close(srcFD) }

        let staged = parent.appendingPathComponent(".\(targetImage.lastPathComponent).restore-\(UUID().uuidString)")
        var promoted = false
        defer {
            if !promoted {
                _ = unlink(staged.path)
            }
        }

        let (written, actualSHA) = try streamCopyAndHash(
            fromFD: srcFD,
            toURL: staged,
            permissions: manifest.posixPermissions,
            writeHook: writeHook)
        guard written == manifest.logicalBytes, actualSHA == manifest.sha256 else {
            throw MicropodError.message(
                "failedPrecondition: restored image failed post-copy verification "
                    + "(expected \(manifest.sha256), got \(actualSHA))")
        }

        let placed: Int32 =
            replaceExisting
            ? rename(staged.path, targetImage.path)
            : renamex_np(staged.path, targetImage.path, UInt32(RENAME_EXCL))
        guard placed == 0 else {
            let code = errno
            if !replaceExisting && code == EEXIST {
                throw MicropodError.message(
                    "alreadyExists: target image \(targetImage.path) already exists (pass --replace to overwrite)")
            }
            throw MicropodError.message("failed to place restored image at \(targetImage.path): \(describeErrno(code))")
        }
        syncPath(parent)
        promoted = true
        return verification
    }

    // MARK: - Streaming I/O Helpers

    private static func streamCopyAndHash(
        fromFD srcFD: Int32,
        toURL dstURL: URL,
        permissions: UInt16,
        writeHook: WriteChunkHook?
    ) throws -> (bytes: UInt64, sha256: String) {
        let dstFD = Darwin.open(dstURL.path, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC, mode_t(permissions))
        guard dstFD >= 0 else {
            throw MicropodError.message("cannot create staged file \(dstURL.path): \(describeErrno(errno))")
        }
        defer { Darwin.close(dstFD) }

        var hasher = SHA256()
        var buffer = [UInt8](repeating: 0, count: streamBufferSize)
        var totalWritten: UInt64 = 0
        var chunkIndex = 0

        while true {
            let n = buffer.withUnsafeMutableBytes { raw in
                Darwin.read(srcFD, raw.baseAddress, raw.count)
            }
            if n == 0 { break }
            if n < 0 {
                if errno == EINTR { continue }
                throw MicropodError.message("read failed during backup stream: \(describeErrno(errno))")
            }
            if let writeHook {
                try writeHook(chunkIndex, totalWritten)
            }
            var offset = 0
            while offset < n {
                let w = buffer.withUnsafeBytes { raw in
                    Darwin.write(dstFD, raw.baseAddress!.advanced(by: offset), n - offset)
                }
                if w < 0 {
                    if errno == EINTR { continue }
                    throw MicropodError.message("write failed during backup stream: \(describeErrno(errno))")
                }
                offset += w
            }
            buffer.withUnsafeBytes { raw in
                hasher.update(bufferPointer: UnsafeRawBufferPointer(start: raw.baseAddress, count: n))
            }
            totalWritten += UInt64(n)
            chunkIndex += 1
        }

        _ = fchmod(dstFD, mode_t(permissions))
        guard fcntl(dstFD, F_FULLFSYNC) == 0 || fsync(dstFD) == 0 else {
            throw MicropodError.message("durable sync failed for \(dstURL.path): \(describeErrno(errno))")
        }
        let digest = hasher.finalize().map { String(format: "%02x", $0) }.joined()
        return (totalWritten, digest)
    }

    private static func hashFile(at url: URL) throws -> (bytes: UInt64, sha256: String) {
        let fd = Darwin.open(url.path, O_RDONLY | O_CLOEXEC)
        guard fd >= 0 else {
            throw MicropodError.message("cannot open \(url.path): \(describeErrno(errno))")
        }
        defer { Darwin.close(fd) }

        var hasher = SHA256()
        var buffer = [UInt8](repeating: 0, count: streamBufferSize)
        var total: UInt64 = 0
        while true {
            let n = buffer.withUnsafeMutableBytes { raw in
                Darwin.read(fd, raw.baseAddress, raw.count)
            }
            if n == 0 { break }
            if n < 0 {
                if errno == EINTR { continue }
                throw MicropodError.message("read failed while verifying \(url.path): \(describeErrno(errno))")
            }
            buffer.withUnsafeBytes { raw in
                hasher.update(bufferPointer: UnsafeRawBufferPointer(start: raw.baseAddress, count: n))
            }
            total += UInt64(n)
        }
        let digest = hasher.finalize().map { String(format: "%02x", $0) }.joined()
        return (total, digest)
    }

    private static func writeDurableJSON<T: Encodable>(_ value: T, to url: URL) throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        encoder.dateEncodingStrategy = .iso8601
        let data = try encoder.encode(value)
        let fd = Darwin.open(url.path, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC, 0o644)
        guard fd >= 0 else {
            throw MicropodError.message("cannot create staged manifest \(url.path): \(describeErrno(errno))")
        }
        defer { Darwin.close(fd) }
        var offset = 0
        try data.withUnsafeBytes { raw in
            while offset < raw.count {
                let w = Darwin.write(fd, raw.baseAddress!.advanced(by: offset), raw.count - offset)
                if w < 0 {
                    if errno == EINTR { continue }
                    throw MicropodError.message("write failed for manifest: \(describeErrno(errno))")
                }
                offset += w
            }
        }
        guard fcntl(fd, F_FULLFSYNC) == 0 || fsync(fd) == 0 else {
            throw MicropodError.message("durable sync failed for manifest: \(describeErrno(errno))")
        }
    }

    private static func syncPath(_ url: URL) {
        let fd = Darwin.open(url.path, O_RDONLY | O_CLOEXEC)
        guard fd >= 0 else { return }
        defer { Darwin.close(fd) }
        if fcntl(fd, F_FULLFSYNC) != 0 {
            _ = fsync(fd)
        }
    }

    private static func describeErrno(_ code: Int32) -> String {
        String(cString: strerror(code))
    }
}

// MARK: - Truthful Storage Ownership & Allocation Reconciliation (#168)

/// Storage domain identity separating persistent user/cluster data from disposable caches.
public enum StorageDomain: String, Codable, Sendable, CaseIterable {
    case hvfDisk = "hvf-disk"
    case hvfCaches = "hvf-caches"
    case namedVolumes = "named-volumes"
    case volumeClones = "volume-clones"
    case sandboxBaseImages = "sandbox-base-images"
    case sandboxCheckpoints = "sandbox-checkpoints"
    case buildContexts = "build-contexts"
    case sharedFSChunks = "sharedfs-chunks"
    case sharedFSViews = "sharedfs-views"
    case k8sState = "k8s-state"

    /// Persistent stores hold user or cluster state and are never disposable cache by default.
    public var isDisposableCache: Bool {
        switch self {
        case .hvfCaches, .sandboxBaseImages, .buildContexts, .sharedFSChunks, .sharedFSViews:
            return true
        case .hvfDisk, .namedVolumes, .volumeClones, .sandboxCheckpoints, .k8sState:
            return false
        }
    }
}

/// Accounting observation for one storage store without conflating logical size,
/// distinct content, stored representation, allocated blocks, and APFS CoW overlap.
public struct StorageStoreEntry: Codable, Sendable, Equatable {
    public let domain: StorageDomain
    public let owner: String
    public let format: String
    public let path: String
    public let isDisposableCache: Bool
    /// Path-logical bytes (`st_size` sum across regular files).
    public let logicalBytes: UInt64
    /// Distinct content bytes deduplicated by content digest when known (`nil` when unavailable).
    public let distinctContentBytes: UInt64?
    /// Stored representation bytes (e.g., compressed chunks or tar payloads) when tracked.
    public let storedBytes: UInt64?
    /// Allocated filesystem blocks (`st_blocks * 512`) when measurable (`nil` when path unavailable).
    public let allocatedBytes: UInt64?
    /// True when files under this store are APFS `clonefile` clones whose extents
    /// overlap another store; their `allocatedBytes` MUST NOT be added to unique
    /// physical usage.
    public let cloneSharedOverlap: Bool
    /// Observed host disk reclamation after an explicit trim/GC operation (`nil` when not observed).
    public let observedReclaimedBytes: UInt64?
    /// Explicit attribution gaps instead of fabricating zeros.
    public let unavailableAttribution: [String]

    public init(
        domain: StorageDomain,
        owner: String,
        format: String,
        path: String,
        isDisposableCache: Bool? = nil,
        logicalBytes: UInt64,
        distinctContentBytes: UInt64? = nil,
        storedBytes: UInt64? = nil,
        allocatedBytes: UInt64? = nil,
        cloneSharedOverlap: Bool = false,
        observedReclaimedBytes: UInt64? = nil,
        unavailableAttribution: [String] = []
    ) {
        self.domain = domain
        self.owner = owner
        self.format = format
        self.path = path
        self.isDisposableCache = isDisposableCache ?? domain.isDisposableCache
        self.logicalBytes = logicalBytes
        self.distinctContentBytes = distinctContentBytes
        self.storedBytes = storedBytes
        self.allocatedBytes = allocatedBytes
        self.cloneSharedOverlap = cloneSharedOverlap
        self.observedReclaimedBytes = observedReclaimedBytes
        self.unavailableAttribution = unavailableAttribution
    }
}

/// Reconciled multi-store accounting summary that separates additive unique physical
/// allocations from non-additive APFS clone-shared extents.
public struct StorageAccountingReport: Codable, Sendable, Equatable {
    public let measuredAt: Date
    public let entries: [StorageStoreEntry]
    /// Sum of logical sizes across all entries.
    public let totalLogicalBytes: UInt64
    /// Sum of allocated bytes for stores WITHOUT APFS clone-shared overlap.
    public let additiveAllocatedBytes: UInt64
    /// Sum of `st_blocks * 512` across clone-shared stores (reported separately,
    /// NEVER summed into `additiveAllocatedBytes` as unique physical disk usage).
    public let nonAdditiveCloneAllocatedBytes: UInt64
    /// Sum of allocated bytes across disposable caches (non-clone stores only).
    public let disposableCacheAllocatedBytes: UInt64
    /// Sum of allocated bytes across persistent user/cluster stores (non-clone stores only).
    public let persistentAllocatedBytes: UInt64
    /// Domains where allocation or attribution data was unavailable.
    public let unavailableDomains: [StorageDomain]

    public init(
        measuredAt: Date = Date(),
        entries: [StorageStoreEntry]
    ) {
        self.measuredAt = measuredAt
        self.entries = entries
        self.totalLogicalBytes = entries.reduce(0) { $0 &+ $1.logicalBytes }
        self.additiveAllocatedBytes =
            entries
            .filter { !$0.cloneSharedOverlap }
            .reduce(0) { $0 &+ ($1.allocatedBytes ?? 0) }
        self.nonAdditiveCloneAllocatedBytes =
            entries
            .filter { $0.cloneSharedOverlap }
            .reduce(0) { $0 &+ ($1.allocatedBytes ?? 0) }
        self.disposableCacheAllocatedBytes =
            entries
            .filter { !$0.cloneSharedOverlap && $0.isDisposableCache }
            .reduce(0) { $0 &+ ($1.allocatedBytes ?? 0) }
        self.persistentAllocatedBytes =
            entries
            .filter { !$0.cloneSharedOverlap && !$0.isDisposableCache }
            .reduce(0) { $0 &+ ($1.allocatedBytes ?? 0) }
        self.unavailableDomains =
            entries
            .filter { $0.allocatedBytes == nil || !$0.unavailableAttribution.isEmpty }
            .map(\.domain)
    }
}

/// Measures local paths via `lstat(2)` without following symlinks and reconciles
/// multi-store reports cleanly.
public enum StorageAccountant {
    /// Inspects a single file or directory tree, reporting logical (`st_size`) and
    /// allocated (`st_blocks * 512`) bytes. Missing paths report explicit
    /// `unavailableAttribution` rather than pretending 0 allocated bytes were measured.
    public static func inspect(
        path: URL,
        domain: StorageDomain,
        owner: String,
        format: String,
        distinctContentBytes: UInt64? = nil,
        storedBytes: UInt64? = nil,
        cloneSharedOverlap: Bool = false,
        observedReclaimedBytes: UInt64? = nil
    ) -> StorageStoreEntry {
        var st = Darwin.stat()
        guard lstat(path.path, &st) == 0 else {
            return StorageStoreEntry(
                domain: domain,
                owner: owner,
                format: format,
                path: path.path,
                logicalBytes: 0,
                distinctContentBytes: distinctContentBytes,
                storedBytes: storedBytes,
                allocatedBytes: nil,
                cloneSharedOverlap: cloneSharedOverlap,
                observedReclaimedBytes: observedReclaimedBytes,
                unavailableAttribution: ["path-missing-or-unreadable"])
        }

        var logical: UInt64 = 0
        var allocated: UInt64 = 0
        var gaps: [String] = []
        if cloneSharedOverlap {
            gaps.append("apfs-clone-extents-non-additive")
        }
        if distinctContentBytes == nil {
            gaps.append("distinct-content-unmeasured")
        }

        if (st.st_mode & S_IFMT) == S_IFREG {
            logical = UInt64(max(st.st_size, 0))
            allocated = UInt64(max(st.st_blocks, 0)) * 512
        } else if (st.st_mode & S_IFMT) == S_IFDIR {
            var seenInodes = Set<UInt64>()
            if let enumerator = FileManager.default.enumerator(
                at: path,
                includingPropertiesForKeys: nil,
                options: [])
            {
                for case let item as URL in enumerator {
                    var itemStat = Darwin.stat()
                    guard lstat(item.path, &itemStat) == 0 else { continue }
                    guard (itemStat.st_mode & S_IFMT) == S_IFREG else { continue }
                    logical &+= UInt64(max(itemStat.st_size, 0))
                    // Avoid double-counting hard links pointing to the same inode.
                    if seenInodes.insert(itemStat.st_ino).inserted {
                        allocated &+= UInt64(max(itemStat.st_blocks, 0)) * 512
                    }
                }
            }
        }

        return StorageStoreEntry(
            domain: domain,
            owner: owner,
            format: format,
            path: path.path,
            logicalBytes: logical,
            distinctContentBytes: distinctContentBytes,
            storedBytes: storedBytes,
            allocatedBytes: allocated,
            cloneSharedOverlap: cloneSharedOverlap,
            observedReclaimedBytes: observedReclaimedBytes,
            unavailableAttribution: gaps)
    }

    public static func reconcile(entries: [StorageStoreEntry], measuredAt: Date = Date()) -> StorageAccountingReport {
        StorageAccountingReport(measuredAt: measuredAt, entries: entries)
    }
}
