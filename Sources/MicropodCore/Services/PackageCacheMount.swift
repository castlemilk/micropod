import CryptoKit
import Darwin
import Foundation

// MARK: - Mutable Package-Cache Sharing, Promotion & Transfer Semantics (#214)

/// BuildKit-compatible sharing semantics for mutable package/compiler cache mounts.
public enum PackageCacheSharingMode: String, Codable, Sendable, Equatable {
    /// Concurrent writers share a namespace-scoped directory (never a global writable dir).
    case shared
    /// Each concurrent writer receives an isolated copy-on-write working directory.
    case `private`
    /// Concurrent writers serialize per `(trustNamespace, cacheID, platform, toolchain)`.
    case locked
}

/// Trust boundary of a build job or target cache namespace.
public enum PackageCacheTrustTier: String, Codable, Sendable, Equatable {
    case trusted
    case untrusted
}

/// Kind of BuildKit mount. Only `.cache` mounts are eligible for automatic cache snapshots/exports.
public enum PackageCacheMountKind: String, Codable, Sendable, Equatable {
    case cache
    case secret
    case ssh
    case session

    /// Secret, SSH, and transient session mounts are never snapshotted or exported automatically.
    public var isEligibleForSnapshotExport: Bool {
        self == .cache
    }
}

/// Compatibility and isolation key for a mutable package-cache mount.
public struct PackageCacheKey: Codable, Sendable, Equatable, Hashable {
    public let cacheID: String
    public let trustNamespace: String
    public let platform: String
    public let toolchain: String
    public let lockfileDigest: String?

    public init(
        cacheID: String,
        trustNamespace: String,
        platform: String,
        toolchain: String,
        lockfileDigest: String? = nil
    ) throws {
        try Self.validateIdentifier(cacheID, label: "cacheID")
        try Self.validateIdentifier(trustNamespace, label: "trustNamespace")
        try Self.validatePlatform(platform)
        try Self.validateIdentifier(toolchain, label: "toolchain")
        if let lockfileDigest {
            guard !lockfileDigest.isEmpty,
                lockfileDigest.unicodeScalars.allSatisfy({
                    ("a"..."z").contains($0) || ("A"..."Z").contains($0)
                        || ("0"..."9").contains($0) || $0 == ":" || $0 == "-" || $0 == "_"
                })
            else {
                throw MicropodError.message("invalidArgument: invalid lockfileDigest '\(lockfileDigest)'")
            }
        }
        self.cacheID = cacheID
        self.trustNamespace = trustNamespace
        self.platform = platform
        self.toolchain = toolchain
        self.lockfileDigest = lockfileDigest
    }

    /// Stable filesystem-safe directory key scoped strictly to namespace + cache + platform + toolchain.
    public var scopeKey: String {
        let safePlatform = platform.replacingOccurrences(of: "/", with: "_")
        return "\(trustNamespace)__\(cacheID)__\(safePlatform)__\(toolchain)"
    }

    private static func validateIdentifier(_ value: String, label: String) throws {
        guard !value.isEmpty, value.count <= 128,
            let first = value.unicodeScalars.first,
            isAlphaNum(first),
            value.unicodeScalars.allSatisfy({ isAlphaNum($0) || $0 == "-" || $0 == "_" || $0 == "." }),
            !value.contains("..")
        else {
            throw MicropodError.message(
                "invalidArgument: \(label) '\(value)' must be 1..128 safe ASCII characters without '..'")
        }
    }

    private static func validatePlatform(_ value: String) throws {
        let parts = value.split(separator: "/", omittingEmptySubsequences: false)
        guard parts.count == 2 || parts.count == 3,
            parts.allSatisfy({
                !$0.isEmpty && $0.unicodeScalars.allSatisfy { isAlphaNum($0) || $0 == "_" || $0 == "-" }
            })
        else {
            throw MicropodError.message(
                "invalidArgument: platform '\(value)' must match '<os>/<arch>[/<variant>]'")
        }
    }

    private static func isAlphaNum(_ scalar: Unicode.Scalar) -> Bool {
        ("a"..."z").contains(scalar) || ("A"..."Z").contains(scalar) || ("0"..."9").contains(scalar)
    }
}

/// Complete specification of a build step's package-cache mount.
public struct PackageCacheMountSpec: Codable, Sendable, Equatable {
    public let key: PackageCacheKey
    public let trustTier: PackageCacheTrustTier
    public let sharing: PackageCacheSharingMode
    public let mountKind: PackageCacheMountKind
    public let creatorUID: UInt32
    public let creatorGID: UInt32
    public let mode: UInt16
    public let quotaBytes: UInt64?

    public init(
        key: PackageCacheKey,
        trustTier: PackageCacheTrustTier,
        sharing: PackageCacheSharingMode = .shared,
        mountKind: PackageCacheMountKind = .cache,
        creatorUID: UInt32 = 0,
        creatorGID: UInt32 = 0,
        mode: UInt16 = 0o750,
        quotaBytes: UInt64? = nil
    ) throws {
        guard mode != 0, (mode & ~UInt16(0o7777)) == 0 else {
            throw MicropodError.message("invalidArgument: invalid POSIX mode \(String(mode, radix: 8))")
        }
        // Shared cache mounts must never silently become world-writable directories.
        if mountKind == .cache, (mode & 0o002) != 0 {
            throw MicropodError.message(
                "invalidArgument: world-writable mode 0\(String(mode, radix: 8)) is refused for package caches")
        }
        self.key = key
        self.trustTier = trustTier
        self.sharing = sharing
        self.mountKind = mountKind
        self.creatorUID = creatorUID
        self.creatorGID = creatorGID
        self.mode = mode
        self.quotaBytes = quotaBytes
    }
}

/// Active lease returned to a builder step while holding a mutable package cache mount.
public struct PackageCacheLease: Sendable, Equatable {
    public let leaseID: String
    public let spec: PackageCacheMountSpec
    public let workingDirectory: URL
    public let isIsolatedCopy: Bool
    public let acquiredAt: Date
}

/// Persisted ownership/mode metadata stored alongside a working cache directory so
/// Linux guest UID/GID and mode survive host APFS storage and owner restarts.
public struct PackageCacheDirectoryMetadata: Codable, Sendable, Equatable {
    public static let filename = ".micropod-cache-meta.json"

    public let key: PackageCacheKey
    public let trustTier: PackageCacheTrustTier
    public let creatorUID: UInt32
    public let creatorGID: UInt32
    public let mode: UInt16
    public let updatedAt: Date

    public init(
        key: PackageCacheKey,
        trustTier: PackageCacheTrustTier,
        creatorUID: UInt32,
        creatorGID: UInt32,
        mode: UInt16,
        updatedAt: Date = Date()
    ) {
        self.key = key
        self.trustTier = trustTier
        self.creatorUID = creatorUID
        self.creatorGID = creatorGID
        self.mode = mode
        self.updatedAt = Date(timeIntervalSince1970: floor(updatedAt.timeIntervalSince1970))
    }
}

/// Single file entry recorded inside a verified package-cache generation manifest.
public struct PackageCacheFileEntry: Codable, Sendable, Equatable {
    public let relativePath: String
    public let sha256: String
    public let sizeBytes: UInt64
    public let mode: UInt16

    public init(relativePath: String, sha256: String, sizeBytes: UInt64, mode: UInt16) {
        self.relativePath = relativePath
        self.sha256 = sha256
        self.sizeBytes = sizeBytes
        self.mode = mode
    }
}

/// Immutable, checksum-verified package-cache generation manifest.
public struct PackageCacheGenerationManifest: Codable, Sendable, Equatable {
    public static let currentSchema = 1

    public let schema: Int
    public let generationID: String
    public let key: PackageCacheKey
    public let trustTier: PackageCacheTrustTier
    public let creatorUID: UInt32
    public let creatorGID: UInt32
    public let mode: UInt16
    public let files: [PackageCacheFileEntry]
    public let totalBytes: UInt64
    public let contentDigest: String
    public let excludedMounts: [String]
    public let workloadContentNotice: String
    public let createdAt: Date

    public init(
        schema: Int = Self.currentSchema,
        generationID: String,
        key: PackageCacheKey,
        trustTier: PackageCacheTrustTier,
        creatorUID: UInt32,
        creatorGID: UInt32,
        mode: UInt16,
        files: [PackageCacheFileEntry],
        totalBytes: UInt64,
        contentDigest: String,
        excludedMounts: [String] = [],
        workloadContentNotice: String =
            "Engine snapshots exclude secret, ssh, and session mounts automatically; "
            + "files explicitly copied into cache paths by a Dockerfile remain workload-controlled content.",
        createdAt: Date = Date()
    ) {
        self.schema = schema
        self.generationID = generationID
        self.key = key
        self.trustTier = trustTier
        self.creatorUID = creatorUID
        self.creatorGID = creatorGID
        self.mode = mode
        self.files = files
        self.totalBytes = totalBytes
        self.contentDigest = contentDigest
        self.excludedMounts = excludedMounts
        self.workloadContentNotice = workloadContentNotice
        self.createdAt = Date(timeIntervalSince1970: floor(createdAt.timeIntervalSince1970))
    }
}

/// Distinguishes real package-cache restoration from BuildKit `--cache-from` solver cache hits.
public enum PackageCacheRestoreSource: String, Codable, Sendable, Equatable {
    case localWarm = "local-warm"
    case verifiedGeneration = "package-cache-generation"
    case coldMiss = "cold-miss"
    case invalidatedLockfile = "invalidated-lockfile"
    case invalidatedToolchain = "invalidated-toolchain"
    case invalidatedPlatform = "invalidated-platform"
}

/// Phase classification for benchmark and CI cache telemetry measurements.
public enum PackageCacheMeasurementPhase: String, Codable, Sendable, Equatable {
    case cold
    case localWarm = "local-warm"
    case freshBuilderRemoteRestore = "fresh-builder-remote-restore"
    case lockfileInvalidation = "lockfile-invalidation"
    case toolchainInvalidation = "toolchain-invalidation"
}

/// Measured timing and verification receipt for a single package-cache operation.
public struct PackageCachePhaseMeasurement: Codable, Sendable, Equatable {
    public let phase: PackageCacheMeasurementPhase
    public let source: PackageCacheRestoreSource
    public let durationNanoseconds: UInt64
    public let restoredBytes: UInt64
    public let verifiedFileCount: Int
}

/// Receipt returned after preparing or restoring a mutable package cache for a builder.
public struct PackageCacheRestoreReceipt: Codable, Sendable, Equatable {
    public let source: PackageCacheRestoreSource
    /// True ONLY when a compatible, checksum-verified package-cache generation or local warm cache was used.
    /// Never set to true solely because BuildKit `--cache-from` solver cache reported a hit.
    public let packageCacheRestored: Bool
    /// Independently records whether BuildKit `--cache-from` solver cache succeeded.
    public let solverCacheFromHit: Bool
    public let generationID: String?
    public let resolvedNamespace: String?
    public let workingDirectoryPath: String
    public let restoredBytes: UInt64
    public let verifiedFileCount: Int
    public let offlineMode: Bool
    public let measurement: PackageCachePhaseMeasurement
}

/// Atomic pointer file (`current.json`) naming the latest verified published generation.
private struct CurrentGenerationPointer: Codable, Sendable, Equatable {
    let schema: Int
    let generationID: String
    let contentDigest: String
    let trustTier: PackageCacheTrustTier
    let updatedAt: Date
}

/// Coordinates BuildKit mutable package-cache mounts, sharing/locking modes, trust-boundary
/// enforcement, verified generation publication, and remote-store restoration.
///
/// Key guarantees:
/// - `.locked` serializes concurrent writers per `(trustNamespace, cacheID, platform, toolchain)`.
/// - `.private` isolates each writer in an APFS copy-on-write clone directory.
/// - `.shared` scopes writers strictly inside their `(trustNamespace, cacheID, platform, toolchain)` directory.
/// - Mutable writes from failed or cancelled builds persist in `.shared`/`.locked` working directories
///   (no blanket rollback), while incomplete generation exports are never published.
/// - Untrusted jobs can never publish or promote into a trusted namespace even when immutable blobs deduplicate.
/// - `.secret`, `.ssh`, and `.session` mounts are always excluded from automatic snapshots/exports.
public actor PackageCacheCoordinator {
    public let rootDirectory: URL
    public let remoteStoreDirectory: URL

    private var lockedScopes: Set<String> = []
    private var lockWaiters: [String: [CheckedContinuation<Void, Never>]] = [:]

    public init(rootDirectory: URL, remoteStoreDirectory: URL? = nil) throws {
        self.rootDirectory = rootDirectory
        self.remoteStoreDirectory =
            remoteStoreDirectory ?? rootDirectory.appendingPathComponent("remote-store", isDirectory: true)
        try FileManager.default.createDirectory(
            at: workingRoot, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        try FileManager.default.createDirectory(
            at: privateRoot, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        try FileManager.default.createDirectory(
            at: blobsRoot, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        try FileManager.default.createDirectory(
            at: namespacesRoot, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        Self.cleanupOrphanTempEntries(under: self.remoteStoreDirectory)
    }

    private nonisolated var workingRoot: URL {
        rootDirectory.appendingPathComponent("working", isDirectory: true)
    }

    private nonisolated var privateRoot: URL {
        rootDirectory.appendingPathComponent("private", isDirectory: true)
    }

    private nonisolated var blobsRoot: URL {
        remoteStoreDirectory.appendingPathComponent("blobs", isDirectory: true)
    }

    private nonisolated var namespacesRoot: URL {
        remoteStoreDirectory.appendingPathComponent("namespaces", isDirectory: true)
    }

    // MARK: - Path helpers

    public nonisolated func workingDirectory(for key: PackageCacheKey) -> URL {
        workingRoot.appendingPathComponent(key.scopeKey, isDirectory: true)
    }

    private nonisolated func namespaceCacheDir(namespace: String, cacheID: String) -> URL {
        namespacesRoot
            .appendingPathComponent(namespace, isDirectory: true)
            .appendingPathComponent(cacheID, isDirectory: true)
    }

    private nonisolated func currentPointerURL(namespace: String, cacheID: String) -> URL {
        namespaceCacheDir(namespace: namespace, cacheID: cacheID).appendingPathComponent("current.json")
    }

    private nonisolated func generationManifestURL(
        namespace: String, cacheID: String, generationID: String
    ) -> URL {
        namespaceCacheDir(namespace: namespace, cacheID: cacheID)
            .appendingPathComponent("generations", isDirectory: true)
            .appendingPathComponent(generationID, isDirectory: true)
            .appendingPathComponent("manifest.json")
    }

    private nonisolated func blobURL(for sha256: String) -> URL {
        blobsRoot.appendingPathComponent(sha256)
    }

    // MARK: - Mount acquisition & sharing semantics

    /// Acquires a mutable package-cache mount honoring `.shared`, `.private`, or `.locked` semantics.
    public func acquireMount(_ spec: PackageCacheMountSpec) async throws -> PackageCacheLease {
        guard spec.mountKind == .cache else {
            throw MicropodError.message(
                "invalidArgument: mount kind '\(spec.mountKind.rawValue)' is not a mutable package cache")
        }
        let scope = spec.key.scopeKey
        if spec.sharing == .locked {
            await acquireLock(scope: scope)
        }
        do {
            let baseDir = try ensureWorkingDirectory(for: spec)
            let leaseID = UUID().uuidString.lowercased()
            switch spec.sharing {
            case .shared, .locked:
                return PackageCacheLease(
                    leaseID: leaseID,
                    spec: spec,
                    workingDirectory: baseDir,
                    isIsolatedCopy: false,
                    acquiredAt: Date())
            case .private:
                let isolatedDir = privateRoot.appendingPathComponent("\(scope)-\(leaseID)", isDirectory: true)
                try Self.cloneDirectory(from: baseDir, to: isolatedDir, mode: spec.mode)
                return PackageCacheLease(
                    leaseID: leaseID,
                    spec: spec,
                    workingDirectory: isolatedDir,
                    isIsolatedCopy: true,
                    acquiredAt: Date())
            }
        } catch {
            if spec.sharing == .locked {
                releaseLock(scope: scope)
            }
            throw error
        }
    }

    /// Releases a previously acquired lease.
    ///
    /// For `.shared` and `.locked` mounts, any writes made before failure or cancellation
    /// remain intact in the working directory (no blanket rollback). For `.private` mounts,
    /// the isolated working copy is discarded after release.
    public func releaseMount(_ lease: PackageCacheLease) {
        if lease.isIsolatedCopy {
            try? FileManager.default.removeItem(at: lease.workingDirectory)
        }
        if lease.spec.sharing == .locked {
            releaseLock(scope: lease.spec.key.scopeKey)
        }
    }

    /// Executes `body` while holding a package-cache lease, enforcing quota after writes
    /// while preserving `.shared`/`.locked` mutable writes on failure or cancellation.
    public func withMount<T: Sendable>(
        _ spec: PackageCacheMountSpec,
        body: @Sendable (PackageCacheLease) async throws -> T
    ) async throws -> T {
        let lease = try await acquireMount(spec)
        defer { releaseMount(lease) }
        let result = try await body(lease)
        if let quotaBytes = spec.quotaBytes {
            let used = try Self.directoryPayloadBytes(at: lease.workingDirectory)
            if used > quotaBytes {
                throw MicropodError.message(
                    "resourceExhausted: package cache '\(spec.key.cacheID)' used \(used) bytes, exceeding quota \(quotaBytes) bytes"
                )
            }
        }
        return result
    }

    // MARK: - Verified generation publication & trust boundary

    /// Returns only `.cache` mounts eligible for automatic export alongside the list of excluded
    /// `.secret`, `.ssh`, and `.session` mount identifiers.
    public nonisolated static func filterSnapshotMounts(
        _ mounts: [PackageCacheMountSpec]
    ) -> (eligible: [PackageCacheMountSpec], excluded: [String]) {
        var eligible: [PackageCacheMountSpec] = []
        var excluded: [String] = []
        for mount in mounts {
            if mount.mountKind.isEligibleForSnapshotExport {
                eligible.append(mount)
            } else {
                excluded.append("\(mount.mountKind.rawValue):\(mount.key.cacheID)")
            }
        }
        return (eligible, excluded)
    }

    /// Publishes a coherent, checksum-verified generation from a working directory to the remote store.
    ///
    /// - Refuses `.secret`, `.ssh`, and `.session` mounts.
    /// - Refuses untrusted jobs attempting to publish or promote into a trusted namespace even if
    ///   every file blob already exists in the content-addressed blob store.
    /// - Uses staged writes + `F_FULLFSYNC` + atomic pointer rename so an interrupted or failed
    ///   publish never replaces the last verified generation.
    public func publishGeneration(
        from directory: URL,
        spec: PackageCacheMountSpec,
        targetNamespace: String? = nil,
        targetTrustTier: PackageCacheTrustTier? = nil,
        activeMounts: [PackageCacheMountSpec] = [],
        faultHookBeforeCommit: (@Sendable () throws -> Void)? = nil
    ) throws -> PackageCacheGenerationManifest {
        guard spec.mountKind.isEligibleForSnapshotExport else {
            throw MicropodError.message(
                "invalidArgument: \(spec.mountKind.rawValue) mounts are excluded from automatic cache snapshots and exports"
            )
        }
        let resolvedNamespace = targetNamespace ?? spec.key.trustNamespace
        let resolvedTargetTier = targetTrustTier ?? spec.trustTier

        // Trust boundary: untrusted jobs may never promote into or replace a trusted namespace.
        if spec.trustTier == .untrusted && resolvedTargetTier == .trusted {
            throw MicropodError.message(
                "permissionDenied: untrusted job in '\(spec.key.trustNamespace)' cannot publish or promote into trusted namespace '\(resolvedNamespace)'"
            )
        }
        if resolvedNamespace != spec.key.trustNamespace && spec.trustTier == .untrusted {
            throw MicropodError.message(
                "permissionDenied: untrusted job cannot publish across namespaces ('\(spec.key.trustNamespace)' -> '\(resolvedNamespace)')"
            )
        }

        let (_, excludedMounts) = Self.filterSnapshotMounts(activeMounts)

        let collected = try Self.collectFiles(under: directory)
        if let quotaBytes = spec.quotaBytes, collected.totalBytes > quotaBytes {
            throw MicropodError.message(
                "resourceExhausted: cache '\(spec.key.cacheID)' payload \(collected.totalBytes) bytes exceeds quota \(quotaBytes) bytes"
            )
        }

        // Write deduplicated immutable blobs first (content-addressed, F_FULLFSYNC + atomic rename).
        for item in collected.items {
            let dest = blobURL(for: item.entry.sha256)
            if !FileManager.default.fileExists(atPath: dest.path) {
                try Self.writeAtomicDurable(data: item.data, to: dest, mode: 0o600)
            }
        }

        let targetKey = try PackageCacheKey(
            cacheID: spec.key.cacheID,
            trustNamespace: resolvedNamespace,
            platform: spec.key.platform,
            toolchain: spec.key.toolchain,
            lockfileDigest: spec.key.lockfileDigest)
        let generationID = "gen-\(UUID().uuidString.lowercased().prefix(12))"
        let entries = collected.items.map(\.entry)
        let contentDigest = Self.computeContentDigest(entries: entries, key: targetKey)

        let manifest = PackageCacheGenerationManifest(
            generationID: generationID,
            key: targetKey,
            trustTier: resolvedTargetTier,
            creatorUID: spec.creatorUID,
            creatorGID: spec.creatorGID,
            mode: spec.mode,
            files: entries,
            totalBytes: collected.totalBytes,
            contentDigest: contentDigest,
            excludedMounts: excludedMounts)

        let nsDir = namespaceCacheDir(namespace: resolvedNamespace, cacheID: spec.key.cacheID)
        let generationsDir = nsDir.appendingPathComponent("generations", isDirectory: true)
        let stagingDir = generationsDir.appendingPathComponent(".tmp-\(generationID)", isDirectory: true)
        let finalGenDir = generationsDir.appendingPathComponent(generationID, isDirectory: true)

        try FileManager.default.createDirectory(
            at: stagingDir, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        do {
            let manifestData = try Self.makeEncoder().encode(manifest)
            try Self.writeAtomicDurable(
                data: manifestData,
                to: stagingDir.appendingPathComponent("manifest.json"),
                mode: 0o600)
            Self.fsyncDirectory(stagingDir)

            if let faultHookBeforeCommit {
                try faultHookBeforeCommit()
            }

            guard rename(stagingDir.path, finalGenDir.path) == 0 else {
                throw MicropodError.message(
                    "failed to commit generation directory: \(String(cString: strerror(errno)))")
            }
            Self.fsyncDirectory(generationsDir)

            let pointer = CurrentGenerationPointer(
                schema: PackageCacheGenerationManifest.currentSchema,
                generationID: generationID,
                contentDigest: contentDigest,
                trustTier: resolvedTargetTier,
                updatedAt: manifest.createdAt)
            let pointerData = try Self.makeEncoder().encode(pointer)
            try Self.writeAtomicDurable(
                data: pointerData,
                to: currentPointerURL(namespace: resolvedNamespace, cacheID: spec.key.cacheID),
                mode: 0o600)
            Self.fsyncDirectory(nsDir)
        } catch {
            try? FileManager.default.removeItem(at: stagingDir)
            throw error
        }

        return manifest
    }

    /// Returns the currently published verified generation manifest for `(namespace, cacheID)`, if any.
    public func currentGeneration(
        namespace: String, cacheID: String
    ) throws -> PackageCacheGenerationManifest? {
        let ptrURL = currentPointerURL(namespace: namespace, cacheID: cacheID)
        guard FileManager.default.fileExists(atPath: ptrURL.path) else { return nil }
        let ptrData = try Data(contentsOf: ptrURL)
        let pointer = try Self.makeDecoder().decode(CurrentGenerationPointer.self, from: ptrData)
        let manifestURL = generationManifestURL(
            namespace: namespace, cacheID: cacheID, generationID: pointer.generationID)
        guard FileManager.default.fileExists(atPath: manifestURL.path) else {
            throw MicropodError.message(
                "dataLoss: current generation '\(pointer.generationID)' manifest is missing")
        }
        let manifestData = try Data(contentsOf: manifestURL)
        let manifest = try Self.makeDecoder().decode(PackageCacheGenerationManifest.self, from: manifestData)
        guard manifest.contentDigest == pointer.contentDigest else {
            throw MicropodError.message(
                "dataLoss: generation '\(pointer.generationID)' pointer digest does not match manifest")
        }
        return manifest
    }

    // MARK: - Verified restore & phase measurement

    /// Prepares a working directory for a builder, restoring either from local warm state
    /// or from an authorized, checksum-verified generation in the remote store.
    ///
    /// - `allowedReadNamespaces`: explicit read-only fallback namespaces (e.g. a PR build reading
    ///   from a trusted `main` baseline without write authority).
    /// - `offlineMode`: uses local working directory only; never fails when remote store is unreachable.
    /// - `solverCacheFromHit`: records BuildKit `--cache-from` status separately without ever
    ///   falsely reporting `packageCacheRestored = true`.
    public func restoreForBuilder(
        spec: PackageCacheMountSpec,
        allowedReadNamespaces: [String] = [],
        offlineMode: Bool = false,
        strictOwnership: Bool = true,
        solverCacheFromHit: Bool = false
    ) throws -> PackageCacheRestoreReceipt {
        guard spec.mountKind == .cache else {
            throw MicropodError.message(
                "invalidArgument: mount kind '\(spec.mountKind.rawValue)' cannot be restored as a package cache")
        }
        let startedAt = DispatchTime.now().uptimeNanoseconds
        let targetDir = workingDirectory(for: spec.key)

        // 1. Check local warm cache first.
        if let meta = Self.loadDirectoryMetadata(at: targetDir),
            meta.key == spec.key,
            let localStats = try? Self.collectFiles(under: targetDir),
            !localStats.items.isEmpty
        {
            try Self.verifyOwnership(
                expectedUID: spec.creatorUID, expectedGID: spec.creatorGID, expectedMode: spec.mode,
                actualUID: meta.creatorUID, actualGID: meta.creatorGID, actualMode: meta.mode,
                strict: strictOwnership)
            let elapsed = DispatchTime.now().uptimeNanoseconds - startedAt
            let measurement = PackageCachePhaseMeasurement(
                phase: .localWarm,
                source: .localWarm,
                durationNanoseconds: elapsed,
                restoredBytes: localStats.totalBytes,
                verifiedFileCount: localStats.items.count)
            return PackageCacheRestoreReceipt(
                source: .localWarm,
                packageCacheRestored: true,
                solverCacheFromHit: solverCacheFromHit,
                generationID: nil,
                resolvedNamespace: spec.key.trustNamespace,
                workingDirectoryPath: targetDir.path,
                restoredBytes: localStats.totalBytes,
                verifiedFileCount: localStats.items.count,
                offlineMode: offlineMode,
                measurement: measurement)
        }

        // 2. Offline mode never reaches out to remote store; prepare empty local directory.
        if offlineMode {
            _ = try ensureWorkingDirectory(for: spec)
            let elapsed = DispatchTime.now().uptimeNanoseconds - startedAt
            let measurement = PackageCachePhaseMeasurement(
                phase: .cold,
                source: .coldMiss,
                durationNanoseconds: elapsed,
                restoredBytes: 0,
                verifiedFileCount: 0)
            return PackageCacheRestoreReceipt(
                source: .coldMiss,
                packageCacheRestored: false,
                solverCacheFromHit: solverCacheFromHit,
                generationID: nil,
                resolvedNamespace: nil,
                workingDirectoryPath: targetDir.path,
                restoredBytes: 0,
                verifiedFileCount: 0,
                offlineMode: true,
                measurement: measurement)
        }

        // 3. Search authorized namespaces in order: own namespace first, then explicit read-only baselines.
        var candidateNamespaces = [spec.key.trustNamespace]
        for ns in allowedReadNamespaces where !candidateNamespaces.contains(ns) {
            candidateNamespaces.append(ns)
        }

        var invalidationSource: PackageCacheRestoreSource?
        var invalidationPhase: PackageCacheMeasurementPhase = .cold

        for namespace in candidateNamespaces {
            guard let manifest = try currentGeneration(namespace: namespace, cacheID: spec.key.cacheID) else {
                continue
            }
            // Enforce platform, toolchain, and lockfile compatibility.
            if manifest.key.platform != spec.key.platform {
                invalidationSource = .invalidatedPlatform
                invalidationPhase = .toolchainInvalidation
                continue
            }
            if manifest.key.toolchain != spec.key.toolchain {
                invalidationSource = .invalidatedToolchain
                invalidationPhase = .toolchainInvalidation
                continue
            }
            if let wantedLock = spec.key.lockfileDigest,
                let foundLock = manifest.key.lockfileDigest,
                wantedLock != foundLock
            {
                invalidationSource = .invalidatedLockfile
                invalidationPhase = .lockfileInvalidation
                continue
            }

            try Self.verifyOwnership(
                expectedUID: spec.creatorUID, expectedGID: spec.creatorGID, expectedMode: spec.mode,
                actualUID: manifest.creatorUID, actualGID: manifest.creatorGID, actualMode: manifest.mode,
                strict: strictOwnership)

            if let quotaBytes = spec.quotaBytes, manifest.totalBytes > quotaBytes {
                throw MicropodError.message(
                    "resourceExhausted: generation '\(manifest.generationID)' (\(manifest.totalBytes) bytes) exceeds quota \(quotaBytes) bytes"
                )
            }

            // Stage restore in a sibling temp directory and verify every single file's SHA-256
            // plus aggregate content digest BEFORE touching targetDir.
            let expectedDigest = Self.computeContentDigest(entries: manifest.files, key: manifest.key)
            guard expectedDigest == manifest.contentDigest else {
                throw MicropodError.message(
                    "dataLoss: manifest contentDigest mismatch for generation '\(manifest.generationID)'")
            }

            let stageDir = workingRoot.appendingPathComponent(
                ".restore-\(spec.key.scopeKey)-\(UUID().uuidString.prefix(8))", isDirectory: true)
            try FileManager.default.createDirectory(
                at: stageDir, withIntermediateDirectories: true,
                attributes: [.posixPermissions: Int(spec.mode)])
            do {
                var verifiedCount = 0
                var verifiedBytes: UInt64 = 0
                for entry in manifest.files {
                    try Self.validateRelativePath(entry.relativePath)
                    let blob = blobURL(for: entry.sha256)
                    guard FileManager.default.fileExists(atPath: blob.path) else {
                        throw MicropodError.message(
                            "dataLoss: missing blob \(entry.sha256) for '\(entry.relativePath)'")
                    }
                    let data = try Data(contentsOf: blob)
                    let actualHash = Self.sha256Hex(data)
                    guard actualHash == entry.sha256 else {
                        throw MicropodError.message(
                            "dataLoss: checksum mismatch for '\(entry.relativePath)' (expected \(entry.sha256), got \(actualHash))"
                        )
                    }
                    guard UInt64(data.count) == entry.sizeBytes else {
                        throw MicropodError.message(
                            "dataLoss: byte length mismatch for '\(entry.relativePath)'")
                    }
                    let outURL = stageDir.appendingPathComponent(entry.relativePath)
                    try FileManager.default.createDirectory(
                        at: outURL.deletingLastPathComponent(), withIntermediateDirectories: true)
                    try Self.writeAtomicDurable(data: data, to: outURL, mode: Int(entry.mode))
                    verifiedCount += 1
                    verifiedBytes += entry.sizeBytes
                }

                let meta = PackageCacheDirectoryMetadata(
                    key: spec.key,
                    trustTier: spec.trustTier,
                    creatorUID: manifest.creatorUID,
                    creatorGID: manifest.creatorGID,
                    mode: manifest.mode)
                let metaData = try Self.makeEncoder().encode(meta)
                try Self.writeAtomicDurable(
                    data: metaData,
                    to: stageDir.appendingPathComponent(PackageCacheDirectoryMetadata.filename),
                    mode: 0o600)
                Self.fsyncDirectory(stageDir)

                try Self.replaceDirectoryAtomically(source: stageDir, destination: targetDir)
                let elapsed = DispatchTime.now().uptimeNanoseconds - startedAt
                let measurement = PackageCachePhaseMeasurement(
                    phase: .freshBuilderRemoteRestore,
                    source: .verifiedGeneration,
                    durationNanoseconds: elapsed,
                    restoredBytes: verifiedBytes,
                    verifiedFileCount: verifiedCount)
                return PackageCacheRestoreReceipt(
                    source: .verifiedGeneration,
                    packageCacheRestored: true,
                    solverCacheFromHit: solverCacheFromHit,
                    generationID: manifest.generationID,
                    resolvedNamespace: namespace,
                    workingDirectoryPath: targetDir.path,
                    restoredBytes: verifiedBytes,
                    verifiedFileCount: verifiedCount,
                    offlineMode: false,
                    measurement: measurement)
            } catch {
                try? FileManager.default.removeItem(at: stageDir)
                throw error
            }
        }

        // 4. Cold miss or explicit invalidation (lockfile / toolchain / platform).
        _ = try ensureWorkingDirectory(for: spec)
        let source = invalidationSource ?? .coldMiss
        let phase = invalidationSource != nil ? invalidationPhase : .cold
        let elapsed = DispatchTime.now().uptimeNanoseconds - startedAt
        let measurement = PackageCachePhaseMeasurement(
            phase: phase,
            source: source,
            durationNanoseconds: elapsed,
            restoredBytes: 0,
            verifiedFileCount: 0)
        return PackageCacheRestoreReceipt(
            source: source,
            packageCacheRestored: false,
            solverCacheFromHit: solverCacheFromHit,
            generationID: nil,
            resolvedNamespace: nil,
            workingDirectoryPath: targetDir.path,
            restoredBytes: 0,
            verifiedFileCount: 0,
            offlineMode: false,
            measurement: measurement)
    }

    // MARK: - Private helpers

    private func acquireLock(scope: String) async {
        if !lockedScopes.contains(scope) {
            lockedScopes.insert(scope)
            return
        }
        await withCheckedContinuation { continuation in
            lockWaiters[scope, default: []].append(continuation)
        }
    }

    private func releaseLock(scope: String) {
        if var waiters = lockWaiters[scope], !waiters.isEmpty {
            let next = waiters.removeFirst()
            if waiters.isEmpty {
                lockWaiters.removeValue(forKey: scope)
            } else {
                lockWaiters[scope] = waiters
            }
            next.resume()
        } else {
            lockedScopes.remove(scope)
        }
    }

    private func ensureWorkingDirectory(for spec: PackageCacheMountSpec) throws -> URL {
        let dir = workingDirectory(for: spec.key)
        if !FileManager.default.fileExists(atPath: dir.path) {
            try FileManager.default.createDirectory(
                at: dir, withIntermediateDirectories: true,
                attributes: [.posixPermissions: Int(spec.mode)])
        } else {
            _ = chmod(dir.path, mode_t(spec.mode))
        }
        let meta = PackageCacheDirectoryMetadata(
            key: spec.key,
            trustTier: spec.trustTier,
            creatorUID: spec.creatorUID,
            creatorGID: spec.creatorGID,
            mode: spec.mode)
        let metaData = try Self.makeEncoder().encode(meta)
        try Self.writeAtomicDurable(
            data: metaData,
            to: dir.appendingPathComponent(PackageCacheDirectoryMetadata.filename),
            mode: 0o600)
        return dir
    }

    private static func verifyOwnership(
        expectedUID: UInt32, expectedGID: UInt32, expectedMode: UInt16,
        actualUID: UInt32, actualGID: UInt32, actualMode: UInt16,
        strict: Bool
    ) throws {
        guard strict else { return }
        guard expectedUID == actualUID && expectedGID == actualGID && expectedMode == actualMode else {
            throw MicropodError.message(
                "failedPrecondition: cache ownership/mode mismatch "
                    + "(expected \(expectedUID):\(expectedGID) 0\(String(expectedMode, radix: 8)), "
                    + "found \(actualUID):\(actualGID) 0\(String(actualMode, radix: 8)))")
        }
    }

    private static func loadDirectoryMetadata(at dir: URL) -> PackageCacheDirectoryMetadata? {
        let url = dir.appendingPathComponent(PackageCacheDirectoryMetadata.filename)
        guard let data = try? Data(contentsOf: url) else { return nil }
        return try? makeDecoder().decode(PackageCacheDirectoryMetadata.self, from: data)
    }

    private struct CollectedFile {
        let entry: PackageCacheFileEntry
        let data: Data
    }

    private static func collectFiles(under directory: URL) throws -> (items: [CollectedFile], totalBytes: UInt64) {
        let fm = FileManager.default
        guard fm.fileExists(atPath: directory.path) else { return ([], 0) }
        let basePath = directory.standardizedFileURL.path
        let prefix = basePath.hasSuffix("/") ? basePath : basePath + "/"
        guard
            let enumerator = fm.enumerator(
                at: directory.standardizedFileURL,
                includingPropertiesForKeys: [.isRegularFileKey, .isSymbolicLinkKey],
                options: [])
        else { return ([], 0) }

        var items: [CollectedFile] = []
        var totalBytes: UInt64 = 0
        for case let fileURL as URL in enumerator {
            if fileURL.lastPathComponent == PackageCacheDirectoryMetadata.filename { continue }
            let values = try fileURL.resourceValues(forKeys: [.isRegularFileKey, .isSymbolicLinkKey])
            if values.isSymbolicLink == true { continue }
            guard values.isRegularFile == true else { continue }
            let fullPath = fileURL.standardizedFileURL.path
            guard fullPath.hasPrefix(prefix) else { continue }
            let relPath = String(fullPath.dropFirst(prefix.count))
            try validateRelativePath(relPath)
            let data = try Data(contentsOf: fileURL)
            var st = Darwin.stat()
            let fileMode: UInt16 =
                stat(fullPath, &st) == 0 ? UInt16(st.st_mode & 0o777) : UInt16(0o644)
            let hash = sha256Hex(data)
            let size = UInt64(data.count)
            totalBytes += size
            items.append(
                CollectedFile(
                    entry: PackageCacheFileEntry(
                        relativePath: relPath, sha256: hash, sizeBytes: size, mode: fileMode),
                    data: data))
        }
        items.sort { $0.entry.relativePath < $1.entry.relativePath }
        return (items, totalBytes)
    }

    private static func directoryPayloadBytes(at directory: URL) throws -> UInt64 {
        try collectFiles(under: directory).totalBytes
    }

    private static func computeContentDigest(
        entries: [PackageCacheFileEntry], key: PackageCacheKey
    ) -> String {
        var hasher = SHA256()
        hasher.update(data: Data("\(key.scopeKey)\n".utf8))
        for entry in entries.sorted(by: { $0.relativePath < $1.relativePath }) {
            let line = "\(entry.relativePath)|\(entry.sha256)|\(entry.sizeBytes)|\(entry.mode)\n"
            hasher.update(data: Data(line.utf8))
        }
        return hasher.finalize().map { String(format: "%02x", $0) }.joined()
    }

    private static func validateRelativePath(_ path: String) throws {
        guard !path.isEmpty, !path.hasPrefix("/") else {
            throw MicropodError.message("invalidArgument: cache entry path '\(path)' must be relative")
        }
        let components = path.split(separator: "/", omittingEmptySubsequences: false)
        guard !components.contains(".."), !components.contains("") else {
            throw MicropodError.message("invalidArgument: cache entry path '\(path)' contains unsafe traversal")
        }
    }

    private static func cloneDirectory(from source: URL, to destination: URL, mode: UInt16) throws {
        try FileManager.default.createDirectory(
            at: destination.deletingLastPathComponent(), withIntermediateDirectories: true)
        if copyfile(source.path, destination.path, nil, copyfile_flags_t(COPYFILE_CLONE | COPYFILE_RECURSIVE)) != 0 {
            try FileManager.default.copyItem(at: source, to: destination)
        }
        _ = chmod(destination.path, mode_t(mode))
    }

    private static func replaceDirectoryAtomically(source: URL, destination: URL) throws {
        let fm = FileManager.default
        let parent = destination.deletingLastPathComponent()
        if fm.fileExists(atPath: destination.path) {
            let backup = parent.appendingPathComponent(".old-\(UUID().uuidString.prefix(8))", isDirectory: true)
            guard rename(destination.path, backup.path) == 0 else {
                throw MicropodError.message(
                    "failed to swap existing cache directory: \(String(cString: strerror(errno)))")
            }
            if rename(source.path, destination.path) != 0 {
                let code = errno
                _ = rename(backup.path, destination.path)
                throw MicropodError.message(
                    "failed to activate restored cache directory: \(String(cString: strerror(code)))")
            }
            fsyncDirectory(parent)
            try? fm.removeItem(at: backup)
        } else {
            guard rename(source.path, destination.path) == 0 else {
                throw MicropodError.message(
                    "failed to place restored cache directory: \(String(cString: strerror(errno)))")
            }
            fsyncDirectory(parent)
        }
    }

    private static func writeAtomicDurable(data: Data, to url: URL, mode: Int) throws {
        let dir = url.deletingLastPathComponent()
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        let tmp = dir.appendingPathComponent(".\(url.lastPathComponent).tmp-\(UUID().uuidString.prefix(8))")
        let fd = open(tmp.path, O_WRONLY | O_CREAT | O_TRUNC, mode_t(mode))
        guard fd >= 0 else {
            throw MicropodError.message("open \(tmp.path): \(String(cString: strerror(errno)))")
        }
        do {
            try data.withUnsafeBytes { raw in
                guard let base = raw.baseAddress else { return }
                var written = 0
                while written < raw.count {
                    let n = Darwin.write(fd, base.advanced(by: written), raw.count - written)
                    if n < 0 {
                        if errno == EINTR { continue }
                        throw MicropodError.message("write \(tmp.path): \(String(cString: strerror(errno)))")
                    }
                    written += n
                }
            }
            if fcntl(fd, F_FULLFSYNC) != 0 {
                _ = fsync(fd)
            }
            Darwin.close(fd)
            guard rename(tmp.path, url.path) == 0 else {
                let code = errno
                unlink(tmp.path)
                throw MicropodError.message("rename \(url.path): \(String(cString: strerror(code)))")
            }
            fsyncDirectory(dir)
        } catch {
            Darwin.close(fd)
            unlink(tmp.path)
            throw error
        }
    }

    private static func fsyncDirectory(_ url: URL) {
        let fd = open(url.path, O_RDONLY)
        guard fd >= 0 else { return }
        defer { Darwin.close(fd) }
        if fcntl(fd, F_FULLFSYNC) != 0 {
            _ = fsync(fd)
        }
    }

    private static func cleanupOrphanTempEntries(under directory: URL) {
        guard
            let enumerator = FileManager.default.enumerator(
                at: directory, includingPropertiesForKeys: nil, options: [])
        else { return }
        var stale: [URL] = []
        for case let url as URL in enumerator {
            if url.lastPathComponent.hasPrefix(".tmp-") || url.lastPathComponent.contains(".tmp-") {
                stale.append(url)
            }
        }
        for url in stale {
            try? FileManager.default.removeItem(at: url)
        }
    }

    private static func sha256Hex(_ data: Data) -> String {
        SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
    }

    private static func makeEncoder() -> JSONEncoder {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        encoder.dateEncodingStrategy = .iso8601
        return encoder
    }

    private static func makeDecoder() -> JSONDecoder {
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        return decoder
    }
}
