import Darwin
import Foundation

// MARK: - Frontend Selection & Rollout Gate

/// Supported macOS userspace frontends for mounting a reverse Linux filesystem view.
/// Kernel extensions (.kext) and third-party macFUSE installations are explicitly unsupported.
public enum MountedFSFrontendKind: String, Sendable, Codable, CaseIterable {
    /// Apple FSKit userspace filesystem module (primary on macOS 15.4+ / macOS 26+).
    case fskit
    /// Loopback-only userspace NFSv3 server mounted via `mount_nfs` (unentitled/CLI fallback).
    case loopbackNFSv3
}

/// Install, entitlement, signing/trust, and OS compatibility specification for a reverse FS frontend.
public struct MountedFSFrontendSpec: Sendable, Equatable, Codable {
    public let kind: MountedFSFrontendKind
    public let minMacOSMajor: Int
    public let minMacOSMinor: Int
    public let requiredEntitlements: [String]
    public let requiresKernelExtension: Bool
    public let requiresThirdPartyDriver: Bool
    public let trustRequirement: String
    public let mountOptionsSummary: String
    /// Reverse mounted filesystems are never host copy commands (`micropod cp`) or file-browser UI.
    public let isCopyOrBrowserUI: Bool

    public init(
        kind: MountedFSFrontendKind,
        minMacOSMajor: Int,
        minMacOSMinor: Int,
        requiredEntitlements: [String],
        requiresKernelExtension: Bool = false,
        requiresThirdPartyDriver: Bool = false,
        trustRequirement: String,
        mountOptionsSummary: String,
        isCopyOrBrowserUI: Bool = false
    ) {
        self.kind = kind
        self.minMacOSMajor = minMacOSMajor
        self.minMacOSMinor = minMacOSMinor
        self.requiredEntitlements = requiredEntitlements
        self.requiresKernelExtension = requiresKernelExtension
        self.requiresThirdPartyDriver = requiresThirdPartyDriver
        self.trustRequirement = trustRequirement
        self.mountOptionsSummary = mountOptionsSummary
        self.isCopyOrBrowserUI = isCopyOrBrowserUI
    }

    public static let fskitSpec = MountedFSFrontendSpec(
        kind: .fskit,
        minMacOSMajor: 15,
        minMacOSMinor: 4,
        requiredEntitlements: ["com.apple.developer.fskit.fsmodule"],
        requiresKernelExtension: false,
        requiresThirdPartyDriver: false,
        trustRequirement: "Developer ID signed & notarized Micropod.app with user-enabled FSKit extension",
        mountOptionsSummary: "FSKit unary/reverse volume under ~/Micropod/<root> or /Volumes/Micropod/<root>",
        isCopyOrBrowserUI: false
    )

    public static let loopbackNFSv3Spec = MountedFSFrontendSpec(
        kind: .loopbackNFSv3,
        minMacOSMajor: 14,
        minMacOSMinor: 0,
        requiredEntitlements: [],
        requiresKernelExtension: false,
        requiresThirdPartyDriver: false,
        trustRequirement: "Hardened runtime loopback-only (127.0.0.1) userspace server bound to owner UID",
        mountOptionsSummary: "mount_nfs -o vers=3,tcp,soft,intr,retrans=2,timeo=10 127.0.0.1:/<root>",
        isCopyOrBrowserUI: false
    )

    public func isCompatible(macOSMajor: Int, macOSMinor: Int, hasFSKitEntitlement: Bool) -> Bool {
        let osOK = (macOSMajor > minMacOSMajor) || (macOSMajor == minMacOSMajor && macOSMinor >= minMacOSMinor)
        guard osOK else { return false }
        if kind == .fskit {
            return hasFSKitEntitlement
        }
        return true
    }

    public static func recommended(
        macOSMajor: Int,
        macOSMinor: Int,
        hasFSKitEntitlement: Bool
    ) -> MountedFSFrontendSpec? {
        if fskitSpec.isCompatible(
            macOSMajor: macOSMajor, macOSMinor: macOSMinor, hasFSKitEntitlement: hasFSKitEntitlement)
        {
            return fskitSpec
        }
        if loopbackNFSv3Spec.isCompatible(
            macOSMajor: macOSMajor, macOSMinor: macOSMinor, hasFSKitEntitlement: hasFSKitEntitlement)
        {
            return loopbackNFSv3Spec
        }
        return nil
    }
}

/// Rollout gate coupling reverse Linux filesystem availability to the SharedFS qualification matrix.
public struct ReverseFSMatrixGate: Sendable, Equatable, Codable {
    public let sharedFSSemanticsQualified: Bool
    public let reverseMetadataInvalidationVerified: Bool
    public let traversal50kVerified: Bool
    public let boundedResourcesVerified: Bool
    public let frontendTrustVerified: Bool

    public init(
        sharedFSSemanticsQualified: Bool,
        reverseMetadataInvalidationVerified: Bool,
        traversal50kVerified: Bool,
        boundedResourcesVerified: Bool,
        frontendTrustVerified: Bool
    ) {
        self.sharedFSSemanticsQualified = sharedFSSemanticsQualified
        self.reverseMetadataInvalidationVerified = reverseMetadataInvalidationVerified
        self.traversal50kVerified = traversal50kVerified
        self.boundedResourcesVerified = boundedResourcesVerified
        self.frontendTrustVerified = frontendTrustVerified
    }

    public var isRolloutAllowed: Bool {
        sharedFSSemanticsQualified
            && reverseMetadataInvalidationVerified
            && traversal50kVerified
            && boundedResourcesVerified
            && frontendTrustVerified
    }

    public var blockingReasons: [String] {
        var reasons: [String] = []
        if !sharedFSSemanticsQualified {
            reasons.append("SharedFS semantics qualification matrix not passed")
        }
        if !reverseMetadataInvalidationVerified {
            reasons.append("reverse metadata invalidation verification not passed")
        }
        if !traversal50kVerified {
            reasons.append("50k-file traversal correctness benchmark not passed")
        }
        if !boundedResourcesVerified {
            reasons.append("bounded cache/queue/disconnect resource checks not passed")
        }
        if !frontendTrustVerified {
            reasons.append("macOS frontend entitlement/trust verification not passed")
        }
        return reasons
    }
}

// MARK: - Authorization, Policy & Resource Bounds

/// Caller identity presented by the macOS VFS frontend for authorization checks.
public struct ReverseFSPrincipal: Sendable, Equatable, Hashable {
    public enum ClientKind: String, Sendable, Codable {
        case finder
        case shell
        case tool
    }

    public let uid: UInt32
    public let gid: UInt32
    public let pid: Int32
    public let clientKind: ClientKind

    public init(uid: UInt32, gid: UInt32, pid: Int32 = 0, clientKind: ClientKind = .shell) {
        self.uid = uid
        self.gid = gid
        self.pid = pid
        self.clientKind = clientKind
    }

    public static var currentUser: ReverseFSPrincipal {
        ReverseFSPrincipal(uid: getuid(), gid: getgid(), pid: getpid(), clientKind: .shell)
    }
}

/// Per-guest-root export authorization and confinement policy.
public struct GuestRootExportPolicy: Sendable, Equatable, Codable {
    public let guestID: String
    public let rootName: String
    public let guestBasePath: String
    public let readOnly: Bool
    public let allowedOwnerUID: UInt32
    public let allowedOwnerGID: UInt32
    public let allowXattrs: Bool
    public let allowAdvisoryLocks: Bool
    public let maxReadBytes: Int
    public let maxWriteBytes: Int
    public let maxBatchSize: Int

    public init(
        guestID: String,
        rootName: String,
        guestBasePath: String,
        readOnly: Bool = false,
        allowedOwnerUID: UInt32 = getuid(),
        allowedOwnerGID: UInt32 = getgid(),
        allowXattrs: Bool = true,
        allowAdvisoryLocks: Bool = true,
        maxReadBytes: Int = 4 * 1024 * 1024,
        maxWriteBytes: Int = 4 * 1024 * 1024,
        maxBatchSize: Int = 256
    ) {
        self.guestID = guestID
        self.rootName = rootName
        self.guestBasePath = guestBasePath
        self.readOnly = readOnly
        self.allowedOwnerUID = allowedOwnerUID
        self.allowedOwnerGID = allowedOwnerGID
        self.allowXattrs = allowXattrs
        self.allowAdvisoryLocks = allowAdvisoryLocks
        self.maxReadBytes = max(4096, maxReadBytes)
        self.maxWriteBytes = max(4096, maxWriteBytes)
        self.maxBatchSize = max(1, maxBatchSize)
    }
}

/// Hard upper bounds on metadata caches, queued operations, and advisory locks.
public struct ReverseFSResourceBounds: Sendable, Equatable, Codable {
    public let maxCachedInodes: Int
    public let maxCachedDirectories: Int
    public let maxQueuedOperations: Int
    public let maxActiveLocks: Int
    public let metadataTTLSeconds: TimeInterval

    public init(
        maxCachedInodes: Int = 4096,
        maxCachedDirectories: Int = 512,
        maxQueuedOperations: Int = 256,
        maxActiveLocks: Int = 1024,
        metadataTTLSeconds: TimeInterval = 5.0
    ) {
        self.maxCachedInodes = max(16, maxCachedInodes)
        self.maxCachedDirectories = max(8, maxCachedDirectories)
        self.maxQueuedOperations = max(1, maxQueuedOperations)
        self.maxActiveLocks = max(16, maxActiveLocks)
        self.metadataTTLSeconds = max(0.05, metadataTTLSeconds)
    }
}

// MARK: - Errors & POSIX Error Mapping

public enum MountedLinuxFSError: Error, Sendable, Equatable {
    case unknownRoot(String)
    case permissionDenied(String)
    case readOnlyRoot(String)
    case pathEscape(String)
    case crossRootOperation(String)
    case notFound(String)
    case alreadyExists(String)
    case notDirectory(String)
    case isDirectory(String)
    case directoryNotEmpty(String)
    case xattrNotFound(String)
    case xattrUnsupported(String)
    case lockConflict(path: String, heldBy: String)
    case lockUnsupported(String)
    case disconnected(reason: String)
    case queueExhausted(limit: Int)
    case lockLimitExceeded(limit: Int)
    case invalidArgument(String)
    case rolloutBlocked([String])
    case ioError(errno: Int32, detail: String)

    /// Deterministic POSIX errno surfaced to Finder and shell callers.
    public var posixErrno: Int32 {
        switch self {
        case .unknownRoot, .notFound: return ENOENT
        case .permissionDenied: return EACCES
        case .readOnlyRoot: return EROFS
        case .pathEscape: return EPERM
        case .crossRootOperation: return EXDEV
        case .alreadyExists: return EEXIST
        case .notDirectory: return ENOTDIR
        case .isDirectory: return EISDIR
        case .directoryNotEmpty: return ENOTEMPTY
        case .xattrNotFound: return ENOATTR
        case .xattrUnsupported, .lockUnsupported: return ENOTSUP
        case .lockConflict, .queueExhausted: return EAGAIN
        case .lockLimitExceeded: return ENOLCK
        case .disconnected: return ENOTCONN
        case .invalidArgument, .rolloutBlocked: return EINVAL
        case .ioError(let code, _): return code
        }
    }
}

// MARK: - VFS Data Types

public enum ReverseFSNodeKind: String, Sendable, Equatable, Codable {
    case regular
    case directory
    case symlink
}

public struct ReverseFSAttr: Sendable, Equatable, Codable {
    public let inode: UInt64
    public let kind: ReverseFSNodeKind
    public let mode: UInt32
    public let uid: UInt32
    public let gid: UInt32
    public let size: UInt64
    public let mtimeNanos: Int64
    public let ctimeNanos: Int64
    public let nlink: UInt32
    public let generation: UInt64

    public init(
        inode: UInt64,
        kind: ReverseFSNodeKind,
        mode: UInt32,
        uid: UInt32,
        gid: UInt32,
        size: UInt64,
        mtimeNanos: Int64,
        ctimeNanos: Int64,
        nlink: UInt32 = 1,
        generation: UInt64 = 1
    ) {
        self.inode = inode
        self.kind = kind
        self.mode = mode
        self.uid = uid
        self.gid = gid
        self.size = size
        self.mtimeNanos = mtimeNanos
        self.ctimeNanos = ctimeNanos
        self.nlink = nlink
        self.generation = generation
    }
}

public struct ReverseFSDirEntry: Sendable, Equatable, Codable {
    public let name: String
    public let relativePath: String
    public let attr: ReverseFSAttr

    public init(name: String, relativePath: String, attr: ReverseFSAttr) {
        self.name = name
        self.relativePath = relativePath
        self.attr = attr
    }
}

public struct ReverseFSReadDirPage: Sendable, Equatable, Codable {
    public let entries: [ReverseFSDirEntry]
    public let nextCursor: Int?
    public let directoryGeneration: UInt64

    public init(entries: [ReverseFSDirEntry], nextCursor: Int?, directoryGeneration: UInt64) {
        self.entries = entries
        self.nextCursor = nextCursor
        self.directoryGeneration = directoryGeneration
    }
}

public struct ReverseFSReadRequest: Sendable, Equatable {
    public let path: String
    public let offset: UInt64
    public let length: Int

    public init(path: String, offset: UInt64 = 0, length: Int) {
        self.path = path
        self.offset = offset
        self.length = length
    }
}

public struct ReverseFSRenameOptions: OptionSet, Sendable, Hashable {
    public let rawValue: UInt32
    public init(rawValue: UInt32) { self.rawValue = rawValue }
    /// Fail with EEXIST if destination already exists (`RENAME_EXCL` / `RENAME_NOREPLACE`).
    public static let noReplace = ReverseFSRenameOptions(rawValue: 1 << 0)
}

public enum ReverseFSLockMode: String, Sendable, Equatable, Codable {
    case shared
    case exclusive
}

public struct ReverseFSLockRange: Sendable, Equatable, Hashable, Codable {
    public let offset: UInt64
    /// `0` denotes to EOF (matching POSIX `fcntl` `l_len = 0`).
    public let length: UInt64

    public init(offset: UInt64 = 0, length: UInt64 = 0) {
        self.offset = offset
        self.length = length
    }

    public func overlaps(_ other: ReverseFSLockRange) -> Bool {
        let aEnd: UInt64 = length == 0 ? UInt64.max : offset.saturatingAdd(length)
        let bEnd: UInt64 = other.length == 0 ? UInt64.max : other.offset.saturatingAdd(other.length)
        return offset < bEnd && other.offset < aEnd
    }
}

private extension UInt64 {
    func saturatingAdd(_ rhs: UInt64) -> UInt64 {
        let (sum, overflow) = addingReportingOverflow(rhs)
        return overflow ? UInt64.max : sum
    }
}

// MARK: - Reverse Metadata Invalidation & Observability

public enum ReverseInvalidationKind: Sendable, Equatable {
    case pathModified(root: String, path: String)
    case pathRemoved(root: String, path: String)
    case directoryChanged(root: String, path: String)
    case rootGenerationBumped(root: String, generation: UInt64)
}

public struct ReverseInvalidationEvent: Sendable, Equatable {
    public let sequence: UInt64
    public let kind: ReverseInvalidationKind
    public let emittedMonotonicNanos: UInt64

    public init(
        sequence: UInt64,
        kind: ReverseInvalidationKind,
        emittedMonotonicNanos: UInt64 = DispatchTime.now().uptimeNanoseconds
    ) {
        self.sequence = sequence
        self.kind = kind
        self.emittedMonotonicNanos = emittedMonotonicNanos
    }
}

public struct ReverseFSConnectionState: Sendable, Equatable {
    public enum Phase: String, Sendable, Equatable {
        case connected
        case disconnected
    }

    public let phase: Phase
    public let generation: UInt64
    public let disconnectReason: String?

    public init(phase: Phase, generation: UInt64, disconnectReason: String? = nil) {
        self.phase = phase
        self.generation = generation
        self.disconnectReason = disconnectReason
    }
}

public struct ReverseFSStatsSnapshot: Sendable, Equatable {
    public let cachedInodeCount: Int
    public let peakCachedInodeCount: Int
    public let inodeCacheHits: UInt64
    public let inodeCacheMisses: UInt64
    public let inodeCacheEvictions: UInt64
    public let cachedDirectoryCount: Int
    public let peakCachedDirectoryCount: Int
    public let activeOperations: Int
    public let peakActiveOperations: Int
    public let rejectedQueueOperations: UInt64
    public let activeLockCount: Int
    public let invalidationsApplied: UInt64
    public let invalidationCacheEntriesPurged: UInt64
    public let maxInvalidationLatencyNanos: UInt64
    public let meanInvalidationLatencyNanos: UInt64
    public let backendRPCCount: UInt64
    public let connectionState: ReverseFSConnectionState
}

public struct ReverseFSTraversalReport: Sendable, Equatable {
    public let rootName: String
    public let fileCount: Int
    public let directoryCount: Int
    public let symlinkCount: Int
    public let totalBytes: UInt64
    public let durationNanoseconds: UInt64
    public let peakCachedInodes: Int
    public let cacheEvictionsDelta: UInt64
    public let rpcCountDelta: UInt64
    public let correctnessVerified: Bool
}

// MARK: - Safe Path Normalization

/// Normalizes a relative path within an exported guest root, refusing any traversal escape or NUL bytes.
public enum ReverseFSPathSanitizer {
    public static func normalize(_ rawPath: String) throws -> String {
        if rawPath.utf8.contains(0) {
            throw MountedLinuxFSError.pathEscape("path contains NUL byte")
        }
        var parts: [String] = []
        for component in rawPath.split(separator: "/", omittingEmptySubsequences: true) {
            if component == "." {
                continue
            }
            if component == ".." {
                if parts.isEmpty {
                    throw MountedLinuxFSError.pathEscape("path escapes exported guest root: \(rawPath)")
                }
                parts.removeLast()
                continue
            }
            parts.append(String(component))
        }
        return parts.joined(separator: "/")
    }

    public static func parentPath(of normalized: String) -> String {
        guard let slash = normalized.lastIndex(of: "/") else {
            return ""
        }
        return String(normalized[..<slash])
    }

    public static func join(_ parent: String, _ name: String) -> String {
        parent.isEmpty ? name : "\(parent)/\(name)"
    }
}

// MARK: - Guest Filesystem RPC Backend Protocol

/// Transport/backend seam representing the guest-side filesystem RPC server for each exported root.
public protocol MountedLinuxFSBackend: Sendable {
    func stat(root: GuestRootExportPolicy, path: String) throws -> ReverseFSAttr
    func statBatch(
        root: GuestRootExportPolicy,
        paths: [String]
    ) throws -> [String: Result<ReverseFSAttr, MountedLinuxFSError>]
    func read(root: GuestRootExportPolicy, path: String, offset: UInt64, length: Int) throws -> Data
    func write(
        root: GuestRootExportPolicy,
        path: String,
        offset: UInt64,
        data: Data,
        createIfMissing: Bool,
        truncate: Bool,
        mode: UInt32
    ) throws -> ReverseFSAttr
    func mkdir(root: GuestRootExportPolicy, path: String, mode: UInt32) throws -> ReverseFSAttr
    func unlink(root: GuestRootExportPolicy, path: String) throws
    func readdir(
        root: GuestRootExportPolicy,
        path: String,
        cursor: Int,
        limit: Int
    ) throws -> ReverseFSReadDirPage
    func rename(
        root: GuestRootExportPolicy,
        from: String,
        to: String,
        options: ReverseFSRenameOptions
    ) throws
    func getXattr(root: GuestRootExportPolicy, path: String, name: String) throws -> Data
    func setXattr(root: GuestRootExportPolicy, path: String, name: String, value: Data) throws
    func listXattr(root: GuestRootExportPolicy, path: String) throws -> [String]
    func removeXattr(root: GuestRootExportPolicy, path: String, name: String) throws
}

public extension MountedLinuxFSBackend {
    func statBatch(
        root: GuestRootExportPolicy,
        paths: [String]
    ) throws -> [String: Result<ReverseFSAttr, MountedLinuxFSError>] {
        var results: [String: Result<ReverseFSAttr, MountedLinuxFSError>] = [:]
        results.reserveCapacity(paths.count)
        for p in paths {
            do {
                results[p] = .success(try stat(root: root, path: p))
            } catch let err as MountedLinuxFSError {
                results[p] = .failure(err)
            } catch {
                results[p] = .failure(.ioError(errno: EIO, detail: "\(error)"))
            }
        }
        return results
    }
}

// MARK: - Bounded LRU Cache (O(1) Doubly-Linked List + Hash Table)

private final class BoundedLRUCache<Key: Hashable, Value> {
    private final class Node {
        let key: Key
        var value: Value
        var prev: Node?
        var next: Node?

        init(key: Key, value: Value) {
            self.key = key
            self.value = value
        }
    }

    let capacity: Int
    private var map: [Key: Node] = [:]
    private var head: Node?
    private var tail: Node?

    private(set) var peakCount: Int = 0
    private(set) var hits: UInt64 = 0
    private(set) var misses: UInt64 = 0
    private(set) var evictions: UInt64 = 0

    init(capacity: Int) {
        self.capacity = max(1, capacity)
        self.map.reserveCapacity(min(capacity, 4096))
    }

    var count: Int { map.count }

    func get(_ key: Key) -> Value? {
        guard let node = map[key] else {
            misses += 1
            return nil
        }
        hits += 1
        moveToHead(node)
        return node.value
    }

    func put(_ key: Key, _ value: Value) {
        if let existing = map[key] {
            existing.value = value
            moveToHead(existing)
            return
        }
        let node = Node(key: key, value: value)
        map[key] = node
        insertAtHead(node)
        while map.count > capacity {
            evictTail()
        }
        if map.count > peakCount {
            peakCount = map.count
        }
    }

    @discardableResult
    func remove(_ key: Key) -> Bool {
        guard let node = map.removeValue(forKey: key) else { return false }
        detach(node)
        return true
    }

    @discardableResult
    func removeAll(where predicate: (Key) -> Bool) -> Int {
        let keysToRemove = map.keys.filter(predicate)
        for key in keysToRemove {
            _ = remove(key)
        }
        return keysToRemove.count
    }

    @discardableResult
    func clear() -> Int {
        let n = map.count
        map.removeAll(keepingCapacity: false)
        head = nil
        tail = nil
        return n
    }

    private func moveToHead(_ node: Node) {
        guard head !== node else { return }
        detach(node)
        insertAtHead(node)
    }

    private func insertAtHead(_ node: Node) {
        node.prev = nil
        node.next = head
        head?.prev = node
        head = node
        if tail == nil {
            tail = node
        }
    }

    private func detach(_ node: Node) {
        if let prev = node.prev {
            prev.next = node.next
        } else {
            head = node.next
        }
        if let next = node.next {
            next.prev = node.prev
        } else {
            tail = node.prev
        }
        node.prev = nil
        node.next = nil
    }

    private func evictTail() {
        guard let victim = tail else { return }
        detach(victim)
        map.removeValue(forKey: victim.key)
        evictions += 1
    }
}

// MARK: - Mounted Linux Filesystem View Engine

/// Host-side mounted reverse Linux filesystem view engine with per-root authorization,
/// bounded LRU metadata/directory caches, batched RPC support, POSIX advisory locks,
/// reverse guest-to-host metadata invalidation, and disconnect fail-fast recovery.
public final class MountedLinuxFSView: @unchecked Sendable {
    private struct CacheKey: Hashable {
        let root: String
        let path: String
    }

    private struct DirCacheKey: Hashable {
        let root: String
        let path: String
        let cursor: Int
        let limit: Int
    }

    private struct CachedAttr {
        let attr: ReverseFSAttr
        let cachedAtNanos: UInt64
        let mountGeneration: UInt64
    }

    private struct CachedDirPage {
        let page: ReverseFSReadDirPage
        let cachedAtNanos: UInt64
        let mountGeneration: UInt64
    }

    private struct LockEntry {
        let owner: String
        let mode: ReverseFSLockMode
        let range: ReverseFSLockRange
    }

    public let frontend: MountedFSFrontendSpec
    public let bounds: ReverseFSResourceBounds
    private let backend: any MountedLinuxFSBackend

    private let lock = NSLock()
    private var roots: [String: GuestRootExportPolicy] = [:]
    private let inodeCache: BoundedLRUCache<CacheKey, CachedAttr>
    private let dirCache: BoundedLRUCache<DirCacheKey, CachedDirPage>
    private var locksByPath: [CacheKey: [LockEntry]] = [:]
    private var activeLockCount: Int = 0

    private var connectionState: ReverseFSConnectionState = ReverseFSConnectionState(
        phase: .connected, generation: 1, disconnectReason: nil)
    private var activeOperations: Int = 0
    private var peakActiveOperations: Int = 0
    private var rejectedQueueOperations: UInt64 = 0
    private var backendRPCCount: UInt64 = 0

    private var invalidationsApplied: UInt64 = 0
    private var invalidationCacheEntriesPurged: UInt64 = 0
    private var totalInvalidationLatencyNanos: UInt64 = 0
    private var maxInvalidationLatencyNanos: UInt64 = 0

    /// Creates a mounted reverse Linux filesystem view.
    /// If `gate` is provided, rollout is blocked when any matrix gate condition is unmet.
    public init(
        frontend: MountedFSFrontendSpec = .fskitSpec,
        bounds: ReverseFSResourceBounds = ReverseFSResourceBounds(),
        backend: any MountedLinuxFSBackend,
        gate: ReverseFSMatrixGate? = nil
    ) throws {
        if frontend.isCopyOrBrowserUI {
            throw MountedLinuxFSError.invalidArgument(
                "copy operations and file-browser UI cannot be registered as a mounted reverse filesystem")
        }
        if let gate, !gate.isRolloutAllowed {
            throw MountedLinuxFSError.rolloutBlocked(gate.blockingReasons)
        }
        self.frontend = frontend
        self.bounds = bounds
        self.backend = backend
        self.inodeCache = BoundedLRUCache(capacity: bounds.maxCachedInodes)
        self.dirCache = BoundedLRUCache(capacity: bounds.maxCachedDirectories)
    }

    // MARK: - Root Registration

    public func registerRoot(_ policy: GuestRootExportPolicy) {
        lock.lock()
        defer { lock.unlock() }
        roots[policy.rootName] = policy
    }

    public func unregisterRoot(_ rootName: String) {
        lock.lock()
        defer { lock.unlock() }
        roots.removeValue(forKey: rootName)
        _ = inodeCache.removeAll { $0.root == rootName }
        _ = dirCache.removeAll { $0.root == rootName }
        let removedLockKeys = locksByPath.keys.filter { $0.root == rootName }
        for key in removedLockKeys {
            activeLockCount -= locksByPath.removeValue(forKey: key)?.count ?? 0
        }
    }

    public func registeredRoots() -> [GuestRootExportPolicy] {
        lock.lock()
        defer { lock.unlock() }
        return roots.values.sorted { $0.rootName < $1.rootName }
    }

    // MARK: - Connection Lifecycle (Disconnect / Offline / Reconnect)

    /// Immediately marks the guest transport offline, purges volatile caches and session locks,
    /// and ensures subsequent operations fail fast with ENOTCONN without queueing retries.
    public func markDisconnected(reason: String) {
        lock.lock()
        defer { lock.unlock() }
        connectionState = ReverseFSConnectionState(
            phase: .disconnected,
            generation: connectionState.generation,
            disconnectReason: reason
        )
        _ = inodeCache.clear()
        _ = dirCache.clear()
        locksByPath.removeAll(keepingCapacity: false)
        activeLockCount = 0
    }

    /// Restores the guest transport with a new generation, ensuring no stale cache entries survive.
    public func reconnect(generation: UInt64? = nil) {
        lock.lock()
        defer { lock.unlock() }
        let nextGen = generation ?? (connectionState.generation + 1)
        connectionState = ReverseFSConnectionState(
            phase: .connected,
            generation: max(nextGen, connectionState.generation + 1),
            disconnectReason: nil
        )
        _ = inodeCache.clear()
        _ = dirCache.clear()
        locksByPath.removeAll(keepingCapacity: false)
        activeLockCount = 0
    }

    // MARK: - Reverse Guest-to-Host Invalidation

    /// Applies an asynchronous metadata invalidation pushed by the guest agent and records latency.
    @discardableResult
    public func applyInvalidation(_ event: ReverseInvalidationEvent) -> Int {
        let now = DispatchTime.now().uptimeNanoseconds
        let latency = now >= event.emittedMonotonicNanos ? (now - event.emittedMonotonicNanos) : 0

        lock.lock()
        defer { lock.unlock() }

        var purged = 0
        switch event.kind {
        case .pathModified(let root, let rawPath), .pathRemoved(let root, let rawPath):
            let norm = (try? ReverseFSPathSanitizer.normalize(rawPath)) ?? rawPath
            if inodeCache.remove(CacheKey(root: root, path: norm)) {
                purged += 1
            }
            let parent = ReverseFSPathSanitizer.parentPath(of: norm)
            purged += dirCache.removeAll { $0.root == root && $0.path == parent }
            if case .pathRemoved = event.kind {
                // Also drop any cached descendants if a directory was removed.
                let prefix = norm.isEmpty ? "" : "\(norm)/"
                if !prefix.isEmpty {
                    purged += inodeCache.removeAll { $0.root == root && $0.path.hasPrefix(prefix) }
                    purged += dirCache.removeAll {
                        $0.root == root && ($0.path == norm || $0.path.hasPrefix(prefix))
                    }
                }
            }
        case .directoryChanged(let root, let rawPath):
            let norm = (try? ReverseFSPathSanitizer.normalize(rawPath)) ?? rawPath
            if inodeCache.remove(CacheKey(root: root, path: norm)) {
                purged += 1
            }
            purged += dirCache.removeAll { $0.root == root && $0.path == norm }
        case .rootGenerationBumped(let root, _):
            purged += inodeCache.removeAll { $0.root == root }
            purged += dirCache.removeAll { $0.root == root }
        }

        invalidationsApplied += 1
        invalidationCacheEntriesPurged += UInt64(purged)
        totalInvalidationLatencyNanos += latency
        if latency > maxInvalidationLatencyNanos {
            maxInvalidationLatencyNanos = latency
        }
        return purged
    }

    // MARK: - Core POSIX VFS Operations

    public func stat(
        root rootName: String,
        path rawPath: String,
        principal: ReverseFSPrincipal = .currentUser
    ) throws -> ReverseFSAttr {
        let (policy, normalized, gen) = try enterOperation(
            rootName: rootName, rawPath: rawPath, principal: principal, mutating: false)
        defer { leaveOperation() }

        let key = CacheKey(root: rootName, path: normalized)
        if let cached = lookupCachedAttr(key: key, mountGeneration: gen) {
            return cached
        }

        recordRPC()
        let attr = try backend.stat(root: policy, path: normalized)
        storeCachedAttr(key: key, attr: attr, mountGeneration: gen)
        return attr
    }

    /// Batched stat RPC: fills cache hits locally and fetches remaining misses in bounded batches.
    public func statBatch(
        root rootName: String,
        paths rawPaths: [String],
        principal: ReverseFSPrincipal = .currentUser
    ) throws -> [String: Result<ReverseFSAttr, MountedLinuxFSError>] {
        let (policy, _, gen) = try enterOperation(
            rootName: rootName, rawPath: "", principal: principal, mutating: false)
        defer { leaveOperation() }

        var results: [String: Result<ReverseFSAttr, MountedLinuxFSError>] = [:]
        results.reserveCapacity(rawPaths.count)
        var misses: [(raw: String, normalized: String)] = []

        for raw in rawPaths {
            do {
                let norm = try ReverseFSPathSanitizer.normalize(raw)
                let key = CacheKey(root: rootName, path: norm)
                if let cached = lookupCachedAttr(key: key, mountGeneration: gen) {
                    results[raw] = .success(cached)
                } else {
                    misses.append((raw, norm))
                }
            } catch let err as MountedLinuxFSError {
                results[raw] = .failure(err)
            }
        }

        var idx = 0
        while idx < misses.count {
            let end = min(idx + policy.maxBatchSize, misses.count)
            let chunk = Array(misses[idx..<end])
            recordRPC()
            let fetched = try backend.statBatch(root: policy, paths: chunk.map(\.normalized))
            for item in chunk {
                if let res = fetched[item.normalized] {
                    if case .success(let attr) = res {
                        storeCachedAttr(
                            key: CacheKey(root: rootName, path: item.normalized),
                            attr: attr,
                            mountGeneration: gen)
                    }
                    results[item.raw] = res
                } else {
                    results[item.raw] = .failure(.notFound(item.normalized))
                }
            }
            idx = end
        }
        return results
    }

    public func read(
        root rootName: String,
        path rawPath: String,
        offset: UInt64 = 0,
        length: Int,
        principal: ReverseFSPrincipal = .currentUser
    ) throws -> Data {
        let (policy, normalized, _) = try enterOperation(
            rootName: rootName, rawPath: rawPath, principal: principal, mutating: false)
        defer { leaveOperation() }

        guard length >= 0 else {
            throw MountedLinuxFSError.invalidArgument("read length cannot be negative")
        }
        let capped = min(length, policy.maxReadBytes)
        recordRPC()
        return try backend.read(root: policy, path: normalized, offset: offset, length: capped)
    }

    public func readBatch(
        root rootName: String,
        requests: [ReverseFSReadRequest],
        principal: ReverseFSPrincipal = .currentUser
    ) throws -> [String: Result<Data, MountedLinuxFSError>] {
        let (policy, _, _) = try enterOperation(
            rootName: rootName, rawPath: "", principal: principal, mutating: false)
        defer { leaveOperation() }

        var results: [String: Result<Data, MountedLinuxFSError>] = [:]
        results.reserveCapacity(requests.count)
        for req in requests {
            do {
                let norm = try ReverseFSPathSanitizer.normalize(req.path)
                guard req.length >= 0 else {
                    throw MountedLinuxFSError.invalidArgument("read length cannot be negative")
                }
                let capped = min(req.length, policy.maxReadBytes)
                recordRPC()
                let data = try backend.read(
                    root: policy, path: norm, offset: req.offset, length: capped)
                results[req.path] = .success(data)
            } catch let err as MountedLinuxFSError {
                results[req.path] = .failure(err)
            } catch {
                results[req.path] = .failure(.ioError(errno: EIO, detail: "\(error)"))
            }
        }
        return results
    }

    @discardableResult
    public func write(
        root rootName: String,
        path rawPath: String,
        offset: UInt64 = 0,
        data: Data,
        createIfMissing: Bool = true,
        truncate: Bool = false,
        mode: UInt32 = 0o644,
        principal: ReverseFSPrincipal = .currentUser
    ) throws -> ReverseFSAttr {
        let (policy, normalized, gen) = try enterOperation(
            rootName: rootName, rawPath: rawPath, principal: principal, mutating: true)
        defer { leaveOperation() }

        if data.count > policy.maxWriteBytes {
            throw MountedLinuxFSError.invalidArgument(
                "write size \(data.count) exceeds maxWriteBytes \(policy.maxWriteBytes)")
        }

        recordRPC()
        let updated = try backend.write(
            root: policy,
            path: normalized,
            offset: offset,
            data: data,
            createIfMissing: createIfMissing,
            truncate: truncate,
            mode: mode
        )
        let parent = ReverseFSPathSanitizer.parentPath(of: normalized)
        lock.lock()
        inodeCache.put(
            CacheKey(root: rootName, path: normalized),
            CachedAttr(
                attr: updated,
                cachedAtNanos: DispatchTime.now().uptimeNanoseconds,
                mountGeneration: gen))
        _ = dirCache.removeAll { $0.root == rootName && $0.path == parent }
        lock.unlock()
        return updated
    }

    @discardableResult
    public func mkdir(
        root rootName: String,
        path rawPath: String,
        mode: UInt32 = 0o755,
        principal: ReverseFSPrincipal = .currentUser
    ) throws -> ReverseFSAttr {
        let (policy, normalized, gen) = try enterOperation(
            rootName: rootName, rawPath: rawPath, principal: principal, mutating: true)
        defer { leaveOperation() }

        recordRPC()
        let attr = try backend.mkdir(root: policy, path: normalized, mode: mode)
        let parent = ReverseFSPathSanitizer.parentPath(of: normalized)
        lock.lock()
        inodeCache.put(
            CacheKey(root: rootName, path: normalized),
            CachedAttr(
                attr: attr,
                cachedAtNanos: DispatchTime.now().uptimeNanoseconds,
                mountGeneration: gen))
        _ = dirCache.removeAll { $0.root == rootName && $0.path == parent }
        lock.unlock()
        return attr
    }

    public func unlink(
        root rootName: String,
        path rawPath: String,
        principal: ReverseFSPrincipal = .currentUser
    ) throws {
        let (policy, normalized, _) = try enterOperation(
            rootName: rootName, rawPath: rawPath, principal: principal, mutating: true)
        defer { leaveOperation() }

        recordRPC()
        try backend.unlink(root: policy, path: normalized)
        let parent = ReverseFSPathSanitizer.parentPath(of: normalized)
        lock.lock()
        _ = inodeCache.remove(CacheKey(root: rootName, path: normalized))
        _ = dirCache.removeAll { $0.root == rootName && ($0.path == parent || $0.path == normalized) }
        if let removed = locksByPath.removeValue(forKey: CacheKey(root: rootName, path: normalized)) {
            activeLockCount -= removed.count
        }
        lock.unlock()
    }

    public func readdir(
        root rootName: String,
        path rawPath: String = "",
        cursor: Int = 0,
        limit: Int = 512,
        principal: ReverseFSPrincipal = .currentUser
    ) throws -> ReverseFSReadDirPage {
        let (policy, normalized, gen) = try enterOperation(
            rootName: rootName, rawPath: rawPath, principal: principal, mutating: false)
        defer { leaveOperation() }

        let safeCursor = max(0, cursor)
        let safeLimit = max(1, min(limit, 4096))
        let dirKey = DirCacheKey(root: rootName, path: normalized, cursor: safeCursor, limit: safeLimit)

        if let cachedPage = lookupCachedDir(key: dirKey, mountGeneration: gen) {
            return cachedPage
        }

        recordRPC()
        let page = try backend.readdir(
            root: policy, path: normalized, cursor: safeCursor, limit: safeLimit)
        let now = DispatchTime.now().uptimeNanoseconds
        lock.lock()
        dirCache.put(
            dirKey,
            CachedDirPage(page: page, cachedAtNanos: now, mountGeneration: gen))
        // Populate bounded inode cache from readdirplus entries (bounded by maxCachedInodes!).
        for entry in page.entries {
            inodeCache.put(
                CacheKey(root: rootName, path: entry.relativePath),
                CachedAttr(attr: entry.attr, cachedAtNanos: now, mountGeneration: gen))
        }
        lock.unlock()
        return page
    }

    public func rename(
        root rootName: String,
        from rawFrom: String,
        to rawTo: String,
        options: ReverseFSRenameOptions = [],
        principal: ReverseFSPrincipal = .currentUser
    ) throws {
        let (policy, fromNorm, _) = try enterOperation(
            rootName: rootName, rawPath: rawFrom, principal: principal, mutating: true)
        defer { leaveOperation() }

        let toNorm = try ReverseFSPathSanitizer.normalize(rawTo)
        recordRPC()
        try backend.rename(root: policy, from: fromNorm, to: toNorm, options: options)

        let fromParent = ReverseFSPathSanitizer.parentPath(of: fromNorm)
        let toParent = ReverseFSPathSanitizer.parentPath(of: toNorm)
        lock.lock()
        _ = inodeCache.remove(CacheKey(root: rootName, path: fromNorm))
        _ = inodeCache.remove(CacheKey(root: rootName, path: toNorm))
        let fromPrefix = fromNorm.isEmpty ? "" : "\(fromNorm)/"
        if !fromPrefix.isEmpty {
            _ = inodeCache.removeAll { $0.root == rootName && $0.path.hasPrefix(fromPrefix) }
            _ = dirCache.removeAll { $0.root == rootName && $0.path.hasPrefix(fromPrefix) }
        }
        _ = dirCache.removeAll {
            $0.root == rootName && ($0.path == fromParent || $0.path == toParent || $0.path == fromNorm)
        }
        lock.unlock()
    }

    // MARK: - Extended Attributes (Finder & Shell Compatibility)

    public func getXattr(
        root rootName: String,
        path rawPath: String,
        name: String,
        principal: ReverseFSPrincipal = .currentUser
    ) throws -> Data {
        let (policy, normalized, _) = try enterOperation(
            rootName: rootName, rawPath: rawPath, principal: principal, mutating: false)
        defer { leaveOperation() }

        guard policy.allowXattrs else {
            throw MountedLinuxFSError.xattrNotFound(name)
        }
        recordRPC()
        return try backend.getXattr(root: policy, path: normalized, name: name)
    }

    public func setXattr(
        root rootName: String,
        path rawPath: String,
        name: String,
        value: Data,
        principal: ReverseFSPrincipal = .currentUser
    ) throws {
        let (policy, normalized, _) = try enterOperation(
            rootName: rootName, rawPath: rawPath, principal: principal, mutating: true)
        defer { leaveOperation() }

        guard policy.allowXattrs else {
            throw MountedLinuxFSError.xattrUnsupported(name)
        }
        recordRPC()
        try backend.setXattr(root: policy, path: normalized, name: name, value: value)
    }

    public func listXattr(
        root rootName: String,
        path rawPath: String,
        principal: ReverseFSPrincipal = .currentUser
    ) throws -> [String] {
        let (policy, normalized, _) = try enterOperation(
            rootName: rootName, rawPath: rawPath, principal: principal, mutating: false)
        defer { leaveOperation() }

        guard policy.allowXattrs else { return [] }
        recordRPC()
        return try backend.listXattr(root: policy, path: normalized)
    }

    public func removeXattr(
        root rootName: String,
        path rawPath: String,
        name: String,
        principal: ReverseFSPrincipal = .currentUser
    ) throws {
        let (policy, normalized, _) = try enterOperation(
            rootName: rootName, rawPath: rawPath, principal: principal, mutating: true)
        defer { leaveOperation() }

        guard policy.allowXattrs else {
            throw MountedLinuxFSError.xattrUnsupported(name)
        }
        recordRPC()
        try backend.removeXattr(root: policy, path: normalized, name: name)
    }

    // MARK: - POSIX Advisory Locking (flock / fcntl)

    public func acquireLock(
        root rootName: String,
        path rawPath: String,
        owner: String,
        mode: ReverseFSLockMode,
        range: ReverseFSLockRange = ReverseFSLockRange(),
        principal: ReverseFSPrincipal = .currentUser
    ) throws {
        let (policy, normalized, _) = try enterOperation(
            rootName: rootName,
            rawPath: rawPath,
            principal: principal,
            mutating: mode == .exclusive)
        defer { leaveOperation() }

        guard policy.allowAdvisoryLocks else {
            throw MountedLinuxFSError.lockUnsupported(rootName)
        }

        let key = CacheKey(root: rootName, path: normalized)
        lock.lock()
        defer { lock.unlock() }

        var entries = locksByPath[key] ?? []
        for existing in entries where existing.owner != owner {
            if existing.range.overlaps(range)
                && (existing.mode == .exclusive || mode == .exclusive)
            {
                throw MountedLinuxFSError.lockConflict(path: normalized, heldBy: existing.owner)
            }
        }

        // Replace any existing lock held by the same owner on the same range (supports upgrade/downgrade).
        let before = entries.count
        entries.removeAll { $0.owner == owner && $0.range == range }
        let removedCount = before - entries.count
        if activeLockCount - removedCount + 1 > bounds.maxActiveLocks {
            throw MountedLinuxFSError.lockLimitExceeded(limit: bounds.maxActiveLocks)
        }
        entries.append(LockEntry(owner: owner, mode: mode, range: range))
        locksByPath[key] = entries
        activeLockCount = activeLockCount - removedCount + 1
    }

    public func releaseLock(
        root rootName: String,
        path rawPath: String,
        owner: String,
        range: ReverseFSLockRange? = nil
    ) throws {
        let normalized = try ReverseFSPathSanitizer.normalize(rawPath)
        let key = CacheKey(root: rootName, path: normalized)
        lock.lock()
        defer { lock.unlock() }
        guard var entries = locksByPath[key] else { return }
        let before = entries.count
        entries.removeAll { entry in
            entry.owner == owner && (range == nil || entry.range == range)
        }
        activeLockCount -= (before - entries.count)
        if entries.isEmpty {
            locksByPath.removeValue(forKey: key)
        } else {
            locksByPath[key] = entries
        }
    }

    /// Releases every advisory lock held by a departing host process/handle.
    public func releaseAllLocks(forOwner owner: String) {
        lock.lock()
        defer { lock.unlock() }
        for key in Array(locksByPath.keys) {
            guard var entries = locksByPath[key] else { continue }
            let before = entries.count
            entries.removeAll { $0.owner == owner }
            activeLockCount -= (before - entries.count)
            if entries.isEmpty {
                locksByPath.removeValue(forKey: key)
            } else {
                locksByPath[key] = entries
            }
        }
    }

    // MARK: - Full Tree Traversal (50k-File Fixture & Correctness Verification)

    /// Walks an exported guest root using paginated `readdirplus`, recording throughput,
    /// cache bounds, and verifying no duplicate paths or broken parent links occur.
    public func traverseTree(
        root rootName: String,
        pageSize: Int = 512,
        principal: ReverseFSPrincipal = .currentUser
    ) throws -> ReverseFSTraversalReport {
        let startNanos = DispatchTime.now().uptimeNanoseconds
        let before = statsSnapshot()

        var queue: [String] = [""]
        var queueIndex = 0
        var fileCount = 0
        var dirCount = 0
        var symlinkCount = 0
        var totalBytes: UInt64 = 0
        var seenPaths = Set<String>()
        var correctnessOK = true

        while queueIndex < queue.count {
            let dirPath = queue[queueIndex]
            queueIndex += 1

            var cursor = 0
            while true {
                let page = try readdir(
                    root: rootName,
                    path: dirPath,
                    cursor: cursor,
                    limit: pageSize,
                    principal: principal)
                for entry in page.entries {
                    if !seenPaths.insert(entry.relativePath).inserted {
                        correctnessOK = false
                    }
                    switch entry.attr.kind {
                    case .regular:
                        fileCount += 1
                        totalBytes += entry.attr.size
                    case .directory:
                        dirCount += 1
                        queue.append(entry.relativePath)
                    case .symlink:
                        symlinkCount += 1
                    }
                }
                if let next = page.nextCursor {
                    cursor = next
                } else {
                    break
                }
            }
        }

        let endNanos = DispatchTime.now().uptimeNanoseconds
        let elapsed = endNanos >= startNanos ? (endNanos - startNanos) : 0
        let after = statsSnapshot()
        if after.peakCachedInodeCount > bounds.maxCachedInodes {
            correctnessOK = false
        }

        return ReverseFSTraversalReport(
            rootName: rootName,
            fileCount: fileCount,
            directoryCount: dirCount,
            symlinkCount: symlinkCount,
            totalBytes: totalBytes,
            durationNanoseconds: elapsed,
            peakCachedInodes: after.peakCachedInodeCount,
            cacheEvictionsDelta: after.inodeCacheEvictions >= before.inodeCacheEvictions
                ? (after.inodeCacheEvictions - before.inodeCacheEvictions) : 0,
            rpcCountDelta: after.backendRPCCount >= before.backendRPCCount
                ? (after.backendRPCCount - before.backendRPCCount) : 0,
            correctnessVerified: correctnessOK
        )
    }

    // MARK: - Observability

    public func statsSnapshot() -> ReverseFSStatsSnapshot {
        lock.lock()
        defer { lock.unlock() }
        let meanInv: UInt64 =
            invalidationsApplied > 0 ? totalInvalidationLatencyNanos / invalidationsApplied : 0
        return ReverseFSStatsSnapshot(
            cachedInodeCount: inodeCache.count,
            peakCachedInodeCount: inodeCache.peakCount,
            inodeCacheHits: inodeCache.hits,
            inodeCacheMisses: inodeCache.misses,
            inodeCacheEvictions: inodeCache.evictions,
            cachedDirectoryCount: dirCache.count,
            peakCachedDirectoryCount: dirCache.peakCount,
            activeOperations: activeOperations,
            peakActiveOperations: peakActiveOperations,
            rejectedQueueOperations: rejectedQueueOperations,
            activeLockCount: activeLockCount,
            invalidationsApplied: invalidationsApplied,
            invalidationCacheEntriesPurged: invalidationCacheEntriesPurged,
            maxInvalidationLatencyNanos: maxInvalidationLatencyNanos,
            meanInvalidationLatencyNanos: meanInv,
            backendRPCCount: backendRPCCount,
            connectionState: connectionState
        )
    }

    // MARK: - Internal Gatekeeping

    private func enterOperation(
        rootName: String,
        rawPath: String,
        principal: ReverseFSPrincipal,
        mutating: Bool
    ) throws -> (GuestRootExportPolicy, String, UInt64) {
        let normalized = try ReverseFSPathSanitizer.normalize(rawPath)

        lock.lock()
        if connectionState.phase == .disconnected {
            let reason = connectionState.disconnectReason ?? "guest transport disconnected"
            lock.unlock()
            throw MountedLinuxFSError.disconnected(reason: reason)
        }
        guard let policy = roots[rootName] else {
            lock.unlock()
            throw MountedLinuxFSError.unknownRoot(rootName)
        }
        if principal.uid != policy.allowedOwnerUID {
            lock.unlock()
            throw MountedLinuxFSError.permissionDenied(
                "uid \(principal.uid) is not authorized for root \(rootName) (owner \(policy.allowedOwnerUID))")
        }
        if mutating && policy.readOnly {
            lock.unlock()
            throw MountedLinuxFSError.readOnlyRoot(rootName)
        }
        if activeOperations >= bounds.maxQueuedOperations {
            rejectedQueueOperations += 1
            lock.unlock()
            throw MountedLinuxFSError.queueExhausted(limit: bounds.maxQueuedOperations)
        }
        activeOperations += 1
        if activeOperations > peakActiveOperations {
            peakActiveOperations = activeOperations
        }
        let gen = connectionState.generation
        lock.unlock()
        return (policy, normalized, gen)
    }

    private func leaveOperation() {
        lock.lock()
        activeOperations = max(0, activeOperations - 1)
        lock.unlock()
    }

    private func recordRPC() {
        lock.lock()
        backendRPCCount += 1
        lock.unlock()
    }

    private func lookupCachedAttr(key: CacheKey, mountGeneration: UInt64) -> ReverseFSAttr? {
        let ttlNanos = UInt64(bounds.metadataTTLSeconds * 1_000_000_000)
        lock.lock()
        defer { lock.unlock() }
        let now = DispatchTime.now().uptimeNanoseconds
        guard let cached = inodeCache.get(key) else { return nil }
        let expired = now >= cached.cachedAtNanos && (now - cached.cachedAtNanos) > ttlNanos
        if cached.mountGeneration != mountGeneration || expired {
            _ = inodeCache.remove(key)
            return nil
        }
        return cached.attr
    }

    private func storeCachedAttr(key: CacheKey, attr: ReverseFSAttr, mountGeneration: UInt64) {
        lock.lock()
        let now = DispatchTime.now().uptimeNanoseconds
        inodeCache.put(
            key,
            CachedAttr(attr: attr, cachedAtNanos: now, mountGeneration: mountGeneration))
        lock.unlock()
    }

    private func lookupCachedDir(key: DirCacheKey, mountGeneration: UInt64) -> ReverseFSReadDirPage? {
        let ttlNanos = UInt64(bounds.metadataTTLSeconds * 1_000_000_000)
        lock.lock()
        defer { lock.unlock() }
        let now = DispatchTime.now().uptimeNanoseconds
        guard let cached = dirCache.get(key) else { return nil }
        let expired = now >= cached.cachedAtNanos && (now - cached.cachedAtNanos) > ttlNanos
        if cached.mountGeneration != mountGeneration || expired {
            _ = dirCache.remove(key)
            return nil
        }
        return cached.page
    }
}

// MARK: - Local POSIX Directory Backend (Real OS File/Xattr/Symlink Containment)

/// POSIX directory-backed implementation of `MountedLinuxFSBackend` for end-to-end validation
/// of real `stat`, `read`, `write`, `readdir`, atomic `rename`, `xattr`, and symlink-escape confinement.
public final class LocalDirectoryReverseFSBackend: MountedLinuxFSBackend, @unchecked Sendable {
    private let lock = NSLock()
    private var rootDirectories: [String: URL] = [:]

    public init(roots: [String: URL] = [:]) {
        for (name, url) in roots {
            self.rootDirectories[name] = url.resolvingSymlinksInPath()
        }
    }

    public func bind(rootName: String, directory: URL) {
        lock.lock()
        rootDirectories[rootName] = directory.resolvingSymlinksInPath()
        lock.unlock()
    }

    private func resolveConfinedURL(
        rootName: String,
        relativePath: String,
        allowMissingLeaf: Bool = false
    ) throws -> URL {
        lock.lock()
        let base = rootDirectories[rootName]
        lock.unlock()
        guard let base else {
            throw MountedLinuxFSError.unknownRoot(rootName)
        }
        let baseCanonical = base.path
        let candidate = relativePath.isEmpty ? base : base.appendingPathComponent(relativePath)

        // Check every existing ancestor (and target if present) does not escape via symlink.
        let fm = FileManager.default
        if fm.fileExists(atPath: candidate.path) {
            let resolved = candidate.resolvingSymlinksInPath().path
            if resolved != baseCanonical && !resolved.hasPrefix(baseCanonical + "/") {
                throw MountedLinuxFSError.pathEscape(
                    "symlink target escapes exported guest root \(rootName)")
            }
            return candidate
        }

        if !allowMissingLeaf {
            // Also inspect lstat in case it is a broken symlink escaping the root.
            var st = Darwin.stat()
            if lstat(candidate.path, &st) == 0 && (st.st_mode & S_IFMT) == S_IFLNK {
                let resolved = candidate.resolvingSymlinksInPath().path
                if resolved != baseCanonical && !resolved.hasPrefix(baseCanonical + "/") {
                    throw MountedLinuxFSError.pathEscape(
                        "dangling symlink escapes exported guest root \(rootName)")
                }
                return candidate
            }
            throw MountedLinuxFSError.notFound(relativePath)
        }

        let parent = candidate.deletingLastPathComponent()
        let resolvedParent = parent.resolvingSymlinksInPath().path
        if resolvedParent != baseCanonical && !resolvedParent.hasPrefix(baseCanonical + "/") {
            throw MountedLinuxFSError.pathEscape(
                "parent symlink escapes exported guest root \(rootName)")
        }
        return candidate
    }

    private func makeAttr(at url: URL) throws -> ReverseFSAttr {
        var st = Darwin.stat()
        if lstat(url.path, &st) != 0 {
            throw mapErrno(errno, detail: url.path)
        }
        let kind: ReverseFSNodeKind
        switch st.st_mode & S_IFMT {
        case S_IFDIR: kind = .directory
        case S_IFLNK: kind = .symlink
        default: kind = .regular
        }
        let mtime = Int64(st.st_mtimespec.tv_sec) * 1_000_000_000 + Int64(st.st_mtimespec.tv_nsec)
        let ctime = Int64(st.st_ctimespec.tv_sec) * 1_000_000_000 + Int64(st.st_ctimespec.tv_nsec)
        return ReverseFSAttr(
            inode: st.st_ino,
            kind: kind,
            mode: UInt32(st.st_mode & 0o7777),
            uid: st.st_uid,
            gid: st.st_gid,
            size: UInt64(max(0, st.st_size)),
            mtimeNanos: mtime,
            ctimeNanos: ctime,
            nlink: UInt32(st.st_nlink),
            generation: UInt64(st.st_gen)
        )
    }

    private func mapErrno(_ code: Int32, detail: String) -> MountedLinuxFSError {
        switch code {
        case ENOENT: return .notFound(detail)
        case EACCES: return .permissionDenied(detail)
        case EEXIST: return .alreadyExists(detail)
        case ENOTDIR: return .notDirectory(detail)
        case EISDIR: return .isDirectory(detail)
        case ENOTEMPTY: return .directoryNotEmpty(detail)
        case ENOATTR: return .xattrNotFound(detail)
        default: return .ioError(errno: code, detail: detail)
        }
    }

    public func stat(root: GuestRootExportPolicy, path: String) throws -> ReverseFSAttr {
        let url = try resolveConfinedURL(rootName: root.rootName, relativePath: path)
        return try makeAttr(at: url)
    }

    public func read(
        root: GuestRootExportPolicy,
        path: String,
        offset: UInt64,
        length: Int
    ) throws -> Data {
        let url = try resolveConfinedURL(rootName: root.rootName, relativePath: path)
        let fd = Darwin.open(url.path, O_RDONLY | O_CLOEXEC)
        if fd < 0 { throw mapErrno(errno, detail: path) }
        defer { Darwin.close(fd) }
        if length == 0 { return Data() }
        var buf = [UInt8](repeating: 0, count: length)
        let n = Darwin.pread(fd, &buf, length, off_t(offset))
        if n < 0 { throw mapErrno(errno, detail: path) }
        return Data(buf.prefix(n))
    }

    public func write(
        root: GuestRootExportPolicy,
        path: String,
        offset: UInt64,
        data: Data,
        createIfMissing: Bool,
        truncate: Bool,
        mode: UInt32
    ) throws -> ReverseFSAttr {
        let url = try resolveConfinedURL(
            rootName: root.rootName, relativePath: path, allowMissingLeaf: createIfMissing)
        var flags = O_RDWR | O_CLOEXEC
        if createIfMissing { flags |= O_CREAT }
        if truncate { flags |= O_TRUNC }
        let fd = Darwin.open(url.path, flags, mode_t(mode & 0o777))
        if fd < 0 { throw mapErrno(errno, detail: path) }
        defer { Darwin.close(fd) }
        if !data.isEmpty {
            try data.withUnsafeBytes { raw in
                guard let base = raw.baseAddress else { return }
                var written = 0
                while written < raw.count {
                    let n = Darwin.pwrite(
                        fd, base.advanced(by: written), raw.count - written, off_t(offset) + off_t(written))
                    if n < 0 { throw mapErrno(errno, detail: path) }
                    written += n
                }
            }
        }
        return try makeAttr(at: url)
    }

    public func mkdir(
        root: GuestRootExportPolicy,
        path: String,
        mode: UInt32
    ) throws -> ReverseFSAttr {
        let url = try resolveConfinedURL(
            rootName: root.rootName, relativePath: path, allowMissingLeaf: true)
        if Darwin.mkdir(url.path, mode_t(mode & 0o777)) != 0 {
            throw mapErrno(errno, detail: path)
        }
        return try makeAttr(at: url)
    }

    public func unlink(root: GuestRootExportPolicy, path: String) throws {
        let url = try resolveConfinedURL(rootName: root.rootName, relativePath: path)
        var st = Darwin.stat()
        if lstat(url.path, &st) != 0 { throw mapErrno(errno, detail: path) }
        if (st.st_mode & S_IFMT) == S_IFDIR {
            if Darwin.rmdir(url.path) != 0 { throw mapErrno(errno, detail: path) }
        } else {
            if Darwin.unlink(url.path) != 0 { throw mapErrno(errno, detail: path) }
        }
    }

    public func readdir(
        root: GuestRootExportPolicy,
        path: String,
        cursor: Int,
        limit: Int
    ) throws -> ReverseFSReadDirPage {
        let url = try resolveConfinedURL(rootName: root.rootName, relativePath: path)
        let dirAttr = try makeAttr(at: url)
        guard dirAttr.kind == .directory else {
            throw MountedLinuxFSError.notDirectory(path)
        }
        let names = try FileManager.default.contentsOfDirectory(atPath: url.path).sorted()
        let start = min(cursor, names.count)
        let end = min(start + limit, names.count)
        var entries: [ReverseFSDirEntry] = []
        entries.reserveCapacity(end - start)
        for name in names[start..<end] {
            let childURL = url.appendingPathComponent(name)
            let attr = try makeAttr(at: childURL)
            entries.append(
                ReverseFSDirEntry(
                    name: name,
                    relativePath: ReverseFSPathSanitizer.join(path, name),
                    attr: attr))
        }
        let nextCursor = end < names.count ? end : nil
        return ReverseFSReadDirPage(
            entries: entries, nextCursor: nextCursor, directoryGeneration: dirAttr.generation)
    }

    public func rename(
        root: GuestRootExportPolicy,
        from: String,
        to: String,
        options: ReverseFSRenameOptions
    ) throws {
        let srcURL = try resolveConfinedURL(rootName: root.rootName, relativePath: from)
        let dstURL = try resolveConfinedURL(
            rootName: root.rootName, relativePath: to, allowMissingLeaf: true)
        if options.contains(.noReplace) {
            if Darwin.renamex_np(srcURL.path, dstURL.path, UInt32(RENAME_EXCL)) != 0 {
                throw mapErrno(errno, detail: "\(from) -> \(to)")
            }
        } else {
            if Darwin.rename(srcURL.path, dstURL.path) != 0 {
                throw mapErrno(errno, detail: "\(from) -> \(to)")
            }
        }
    }

    public func getXattr(root: GuestRootExportPolicy, path: String, name: String) throws -> Data {
        let url = try resolveConfinedURL(rootName: root.rootName, relativePath: path)
        let size = Darwin.getxattr(url.path, name, nil, 0, 0, XATTR_NOFOLLOW)
        if size < 0 { throw mapErrno(errno, detail: name) }
        if size == 0 { return Data() }
        var buf = [UInt8](repeating: 0, count: size)
        let got = Darwin.getxattr(url.path, name, &buf, size, 0, XATTR_NOFOLLOW)
        if got < 0 { throw mapErrno(errno, detail: name) }
        return Data(buf.prefix(got))
    }

    public func setXattr(
        root: GuestRootExportPolicy,
        path: String,
        name: String,
        value: Data
    ) throws {
        let url = try resolveConfinedURL(rootName: root.rootName, relativePath: path)
        let rc: Int32 = value.withUnsafeBytes { raw in
            Darwin.setxattr(url.path, name, raw.baseAddress, raw.count, 0, XATTR_NOFOLLOW)
        }
        if rc != 0 { throw mapErrno(errno, detail: name) }
    }

    public func listXattr(root: GuestRootExportPolicy, path: String) throws -> [String] {
        let url = try resolveConfinedURL(rootName: root.rootName, relativePath: path)
        let size = Darwin.listxattr(url.path, nil, 0, XATTR_NOFOLLOW)
        if size < 0 { throw mapErrno(errno, detail: path) }
        if size == 0 { return [] }
        var buf = [CChar](repeating: 0, count: size)
        let got = Darwin.listxattr(url.path, &buf, size, XATTR_NOFOLLOW)
        if got < 0 { throw mapErrno(errno, detail: path) }
        var names: [String] = []
        var offset = 0
        while offset < got {
            let slice = buf[offset..<got]
            if let nul = slice.firstIndex(of: 0) {
                let bytes = buf[offset..<nul].map { UInt8(bitPattern: $0) }
                if let str = String(bytes: bytes, encoding: .utf8), !str.isEmpty {
                    names.append(str)
                }
                offset = nul + 1
            } else {
                break
            }
        }
        return names.sorted()
    }

    public func removeXattr(root: GuestRootExportPolicy, path: String, name: String) throws {
        let url = try resolveConfinedURL(rootName: root.rootName, relativePath: path)
        if Darwin.removexattr(url.path, name, XATTR_NOFOLLOW) != 0 {
            throw mapErrno(errno, detail: name)
        }
    }
}

// MARK: - In-Memory Guest Tree Backend (50k-File Fixture & Deterministic Concurrency/Latency Tests)

/// Thread-safe in-memory guest tree backend supporting deterministic 50k-file traversal fixtures,
/// guest-side mutation injection, and optional artificial RPC latency for queue-bound testing.
public final class InMemoryTreeReverseFSBackend: MountedLinuxFSBackend, @unchecked Sendable {
    private struct Node {
        var attr: ReverseFSAttr
        var data: Data
        var children: [String]
        var xattrs: [String: Data]
    }

    private let lock = NSLock()
    private var trees: [String: [String: Node]] = [:]
    private var nextInode: UInt64 = 100
    private var artificialDelayNanos: UInt64 = 0

    public init() {}

    public func setArtificialDelay(nanoseconds: UInt64) {
        lock.lock()
        artificialDelayNanos = nanoseconds
        lock.unlock()
    }

    public func seedRoot(_ rootName: String) {
        lock.lock()
        defer { lock.unlock() }
        let now = Int64(DispatchTime.now().uptimeNanoseconds)
        let rootNode = Node(
            attr: ReverseFSAttr(
                inode: allocateInodeLocked(),
                kind: .directory,
                mode: 0o755,
                uid: 1000,
                gid: 1000,
                size: 4096,
                mtimeNanos: now,
                ctimeNanos: now,
                nlink: 2,
                generation: 1),
            data: Data(),
            children: [],
            xattrs: [:])
        trees[rootName] = ["": rootNode]
    }

    /// Populates a deterministic multi-directory tree containing `directories * filesPerDirectory`
    /// regular files (e.g., 100 x 500 = 50,000 files) for large-tree traversal benchmarks.
    public func populateLargeTree(
        rootName: String,
        directories: Int,
        filesPerDirectory: Int,
        payloadByteLength: Int = 64
    ) {
        lock.lock()
        defer { lock.unlock() }
        let now = Int64(DispatchTime.now().uptimeNanoseconds)
        var map: [String: Node] = [:]
        map.reserveCapacity(1 + directories + directories * filesPerDirectory)
        var topChildren: [String] = []
        topChildren.reserveCapacity(directories)

        let basePayload = Data(repeating: 0x61, count: max(1, payloadByteLength))
        for d in 0..<directories {
            let dirName = String(format: "dir-%03d", d)
            topChildren.append(dirName)
            var fileNames: [String] = []
            fileNames.reserveCapacity(filesPerDirectory)
            for f in 0..<filesPerDirectory {
                let fileName = String(format: "file-%05d.dat", f)
                let relPath = "\(dirName)/\(fileName)"
                fileNames.append(fileName)
                map[relPath] = Node(
                    attr: ReverseFSAttr(
                        inode: allocateInodeLocked(),
                        kind: .regular,
                        mode: 0o644,
                        uid: 1000,
                        gid: 1000,
                        size: UInt64(basePayload.count),
                        mtimeNanos: now,
                        ctimeNanos: now,
                        nlink: 1,
                        generation: 1),
                    data: basePayload,
                    children: [],
                    xattrs: [:])
            }
            map[dirName] = Node(
                attr: ReverseFSAttr(
                    inode: allocateInodeLocked(),
                    kind: .directory,
                    mode: 0o755,
                    uid: 1000,
                    gid: 1000,
                    size: 4096,
                    mtimeNanos: now,
                    ctimeNanos: now,
                    nlink: 2,
                    generation: 1),
                data: Data(),
                children: fileNames,
                xattrs: [:])
        }
        map[""] = Node(
            attr: ReverseFSAttr(
                inode: allocateInodeLocked(),
                kind: .directory,
                mode: 0o755,
                uid: 1000,
                gid: 1000,
                size: 4096,
                mtimeNanos: now,
                ctimeNanos: now,
                nlink: UInt32(2 + directories),
                generation: 1),
            data: Data(),
            children: topChildren,
            xattrs: [:])
        trees[rootName] = map
    }

    /// Simulates a direct Linux guest-side write bypassing the macOS host cache (triggers reverse invalidation).
    @discardableResult
    public func guestSideMutate(rootName: String, path: String, newData: Data) throws -> ReverseFSAttr {
        lock.lock()
        defer { lock.unlock() }
        guard var tree = trees[rootName], var node = tree[path] else {
            throw MountedLinuxFSError.notFound(path)
        }
        let now = Int64(DispatchTime.now().uptimeNanoseconds)
        node.data = newData
        node.attr = ReverseFSAttr(
            inode: node.attr.inode,
            kind: node.attr.kind,
            mode: node.attr.mode,
            uid: node.attr.uid,
            gid: node.attr.gid,
            size: UInt64(newData.count),
            mtimeNanos: now,
            ctimeNanos: now,
            nlink: node.attr.nlink,
            generation: node.attr.generation + 1)
        tree[path] = node
        trees[rootName] = tree
        return node.attr
    }

    private func allocateInodeLocked() -> UInt64 {
        let ino = nextInode
        nextInode += 1
        return ino
    }

    private func maybeDelay() {
        lock.lock()
        let delay = artificialDelayNanos
        lock.unlock()
        if delay > 0 {
            var ts = timespec(tv_sec: Int(delay / 1_000_000_000), tv_nsec: Int(delay % 1_000_000_000))
            nanosleep(&ts, nil)
        }
    }

    public func stat(root: GuestRootExportPolicy, path: String) throws -> ReverseFSAttr {
        maybeDelay()
        lock.lock()
        defer { lock.unlock() }
        guard let node = trees[root.rootName]?[path] else {
            throw MountedLinuxFSError.notFound(path)
        }
        return node.attr
    }

    public func read(
        root: GuestRootExportPolicy,
        path: String,
        offset: UInt64,
        length: Int
    ) throws -> Data {
        maybeDelay()
        lock.lock()
        defer { lock.unlock() }
        guard let node = trees[root.rootName]?[path] else {
            throw MountedLinuxFSError.notFound(path)
        }
        guard node.attr.kind == .regular else {
            throw MountedLinuxFSError.isDirectory(path)
        }
        let start = Int(min(offset, UInt64(node.data.count)))
        let end = min(start + length, node.data.count)
        return node.data.subdata(in: start..<end)
    }

    public func write(
        root: GuestRootExportPolicy,
        path: String,
        offset: UInt64,
        data: Data,
        createIfMissing: Bool,
        truncate: Bool,
        mode: UInt32
    ) throws -> ReverseFSAttr {
        maybeDelay()
        lock.lock()
        defer { lock.unlock() }
        guard var tree = trees[root.rootName] else {
            throw MountedLinuxFSError.unknownRoot(root.rootName)
        }
        let now = Int64(DispatchTime.now().uptimeNanoseconds)
        if var existing = tree[path] {
            var bytes = truncate ? Data() : existing.data
            let start = Int(offset)
            if start > bytes.count {
                bytes.append(Data(repeating: 0, count: start - bytes.count))
            }
            let end = start + data.count
            if end > bytes.count {
                bytes.append(Data(repeating: 0, count: end - bytes.count))
            }
            bytes.replaceSubrange(start..<end, with: data)
            existing.data = bytes
            existing.attr = ReverseFSAttr(
                inode: existing.attr.inode,
                kind: .regular,
                mode: existing.attr.mode,
                uid: existing.attr.uid,
                gid: existing.attr.gid,
                size: UInt64(bytes.count),
                mtimeNanos: now,
                ctimeNanos: now,
                nlink: existing.attr.nlink,
                generation: existing.attr.generation + 1)
            tree[path] = existing
            trees[root.rootName] = tree
            return existing.attr
        }

        guard createIfMissing else { throw MountedLinuxFSError.notFound(path) }
        let parent = ReverseFSPathSanitizer.parentPath(of: path)
        guard var parentNode = tree[parent], parentNode.attr.kind == .directory else {
            throw MountedLinuxFSError.notFound(parent)
        }
        let name = (path as NSString).lastPathComponent
        var bytes = Data()
        let start = Int(offset)
        if start > 0 {
            bytes.append(Data(repeating: 0, count: start))
        }
        bytes.append(data)
        let attr = ReverseFSAttr(
            inode: allocateInodeLocked(),
            kind: .regular,
            mode: mode,
            uid: 1000,
            gid: 1000,
            size: UInt64(bytes.count),
            mtimeNanos: now,
            ctimeNanos: now,
            nlink: 1,
            generation: 1)
        tree[path] = Node(attr: attr, data: bytes, children: [], xattrs: [:])
        parentNode.children.append(name)
        parentNode.children.sort()
        tree[parent] = parentNode
        trees[root.rootName] = tree
        return attr
    }

    public func mkdir(
        root: GuestRootExportPolicy,
        path: String,
        mode: UInt32
    ) throws -> ReverseFSAttr {
        maybeDelay()
        lock.lock()
        defer { lock.unlock() }
        guard var tree = trees[root.rootName] else {
            throw MountedLinuxFSError.unknownRoot(root.rootName)
        }
        if tree[path] != nil { throw MountedLinuxFSError.alreadyExists(path) }
        let parent = ReverseFSPathSanitizer.parentPath(of: path)
        guard var parentNode = tree[parent], parentNode.attr.kind == .directory else {
            throw MountedLinuxFSError.notFound(parent)
        }
        let now = Int64(DispatchTime.now().uptimeNanoseconds)
        let attr = ReverseFSAttr(
            inode: allocateInodeLocked(),
            kind: .directory,
            mode: mode,
            uid: 1000,
            gid: 1000,
            size: 4096,
            mtimeNanos: now,
            ctimeNanos: now,
            nlink: 2,
            generation: 1)
        tree[path] = Node(attr: attr, data: Data(), children: [], xattrs: [:])
        parentNode.children.append((path as NSString).lastPathComponent)
        parentNode.children.sort()
        tree[parent] = parentNode
        trees[root.rootName] = tree
        return attr
    }

    public func unlink(root: GuestRootExportPolicy, path: String) throws {
        maybeDelay()
        lock.lock()
        defer { lock.unlock() }
        guard var tree = trees[root.rootName], let target = tree[path] else {
            throw MountedLinuxFSError.notFound(path)
        }
        if target.attr.kind == .directory && !target.children.isEmpty {
            throw MountedLinuxFSError.directoryNotEmpty(path)
        }
        tree.removeValue(forKey: path)
        let parent = ReverseFSPathSanitizer.parentPath(of: path)
        let name = (path as NSString).lastPathComponent
        if var parentNode = tree[parent] {
            parentNode.children.removeAll { $0 == name }
            tree[parent] = parentNode
        }
        trees[root.rootName] = tree
    }

    public func readdir(
        root: GuestRootExportPolicy,
        path: String,
        cursor: Int,
        limit: Int
    ) throws -> ReverseFSReadDirPage {
        maybeDelay()
        lock.lock()
        defer { lock.unlock() }
        guard let tree = trees[root.rootName], let dirNode = tree[path] else {
            throw MountedLinuxFSError.notFound(path)
        }
        guard dirNode.attr.kind == .directory else {
            throw MountedLinuxFSError.notDirectory(path)
        }
        let start = min(cursor, dirNode.children.count)
        let end = min(start + limit, dirNode.children.count)
        var entries: [ReverseFSDirEntry] = []
        entries.reserveCapacity(end - start)
        for name in dirNode.children[start..<end] {
            let childPath = ReverseFSPathSanitizer.join(path, name)
            if let child = tree[childPath] {
                entries.append(ReverseFSDirEntry(name: name, relativePath: childPath, attr: child.attr))
            }
        }
        let nextCursor = end < dirNode.children.count ? end : nil
        return ReverseFSReadDirPage(
            entries: entries, nextCursor: nextCursor, directoryGeneration: dirNode.attr.generation)
    }

    public func rename(
        root: GuestRootExportPolicy,
        from: String,
        to: String,
        options: ReverseFSRenameOptions
    ) throws {
        maybeDelay()
        lock.lock()
        defer { lock.unlock() }
        guard var tree = trees[root.rootName], let srcNode = tree[from] else {
            throw MountedLinuxFSError.notFound(from)
        }
        if options.contains(.noReplace) && tree[to] != nil {
            throw MountedLinuxFSError.alreadyExists(to)
        }
        let dstParent = ReverseFSPathSanitizer.parentPath(of: to)
        guard var dstParentNode = tree[dstParent], dstParentNode.attr.kind == .directory else {
            throw MountedLinuxFSError.notFound(dstParent)
        }
        let srcParent = ReverseFSPathSanitizer.parentPath(of: from)
        let srcName = (from as NSString).lastPathComponent
        let dstName = (to as NSString).lastPathComponent

        tree.removeValue(forKey: from)
        tree[to] = srcNode

        if srcParent == dstParent {
            dstParentNode.children.removeAll { $0 == srcName || $0 == dstName }
            dstParentNode.children.append(dstName)
            dstParentNode.children.sort()
            tree[dstParent] = dstParentNode
        } else {
            if var srcParentNode = tree[srcParent] {
                srcParentNode.children.removeAll { $0 == srcName }
                tree[srcParent] = srcParentNode
            }
            dstParentNode.children.removeAll { $0 == dstName }
            dstParentNode.children.append(dstName)
            dstParentNode.children.sort()
            tree[dstParent] = dstParentNode
        }
        trees[root.rootName] = tree
    }

    public func getXattr(root: GuestRootExportPolicy, path: String, name: String) throws -> Data {
        maybeDelay()
        lock.lock()
        defer { lock.unlock() }
        guard let node = trees[root.rootName]?[path] else {
            throw MountedLinuxFSError.notFound(path)
        }
        guard let value = node.xattrs[name] else {
            throw MountedLinuxFSError.xattrNotFound(name)
        }
        return value
    }

    public func setXattr(
        root: GuestRootExportPolicy,
        path: String,
        name: String,
        value: Data
    ) throws {
        maybeDelay()
        lock.lock()
        defer { lock.unlock() }
        guard var tree = trees[root.rootName], var node = tree[path] else {
            throw MountedLinuxFSError.notFound(path)
        }
        node.xattrs[name] = value
        tree[path] = node
        trees[root.rootName] = tree
    }

    public func listXattr(root: GuestRootExportPolicy, path: String) throws -> [String] {
        maybeDelay()
        lock.lock()
        defer { lock.unlock() }
        guard let node = trees[root.rootName]?[path] else {
            throw MountedLinuxFSError.notFound(path)
        }
        return node.xattrs.keys.sorted()
    }

    public func removeXattr(root: GuestRootExportPolicy, path: String, name: String) throws {
        maybeDelay()
        lock.lock()
        defer { lock.unlock() }
        guard var tree = trees[root.rootName], var node = tree[path] else {
            throw MountedLinuxFSError.notFound(path)
        }
        guard node.xattrs.removeValue(forKey: name) != nil else {
            throw MountedLinuxFSError.xattrNotFound(name)
        }
        tree[path] = node
        trees[root.rootName] = tree
    }
}
