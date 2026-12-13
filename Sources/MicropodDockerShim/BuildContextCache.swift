import Compression
import Darwin
import Foundation
import MicropodSharedFS

/// Content-addressed build-context cache (the "cache re-use" half of fast
/// rebuilds).
///
/// Every `POST /build` through the shim otherwise pays the same fixed tax:
/// tar upload → extract into a fresh UUID dir → `rm -rf`. This cache keys
/// extracted contexts by a **v2 canonical content tree-hash** (normalized
/// relative paths, POSIX mode bits, file bytes, symlink/hardlink targets,
/// PAX `path`/`linkpath`/`size` and GNU long names, with last-writer-wins
/// duplicate resolution; incidental mtimes and uid/gid metadata ignored):
///
///  1. Stream-parse the tar headers from the validated body, checking root
///     confinement, symlink-parent traversal, entry/size budgets and hashing
///     file contents on the fly → v2 tree-hash.
///  2. Hit: APFS-`clonefile` the retained extracted dir to a fresh build dir
///     (O(1), CoW) and hand it to the builder.
///  3. Miss: extract the validated tar, atomically stage and publish the tree
///     into the cache, then evict oldest-first by unified path-logical cap
///     basis while respecting in-use pins and delete failures.
enum BuildContextHashError: Error, Equatable {
    case emptyBody
    case truncated
    case corrupt(String)
    case tooManyEntries
    case pathEscapesContext(String)
    case expandedSizeExceeded(UInt64)
    case unsupportedEntryType(String)
}

enum BuildContextHasher {
    private static let blockSize = 512
    static let maxEntries = 500_000
    static let defaultMaxExpandedBytes: UInt64 = 4 << 30
    static let defaultMaxGzipExpandedBytes: Int = 512 << 20

    /// Canonical v2 content tree-hash of a tar archive: hex sha256 over
    /// `v2\n` + sorted `kind mode path\0digest\n` lines. Deterministic across
    /// mtime/uid/gid changes, entry order, and tar-variant metadata while
    /// sensitive to executable/mode bits, PAX path/linkpath/size overrides,
    /// and last-writer-wins duplicate members.
    static func treeHash(
        tarData data: Data,
        maxExpandedBytes: UInt64 = defaultMaxExpandedBytes,
        maxEntries: Int = Self.maxEntries
    ) throws -> String {
        try treeManifest(
            tarData: data, maxExpandedBytes: maxExpandedBytes, maxEntries: maxEntries
        ).treeHash
    }

    /// Tree-hash plus the effective deduplicated per-file manifest (path →
    /// content digest + size). File digests are chunk-store content hashes, so
    /// manifests quantify cross-context sharing (`BuildCacheStore.sharedBytes`).
    static func treeManifest(
        tarData data: Data,
        maxExpandedBytes: UInt64 = defaultMaxExpandedBytes,
        maxEntries: Int = Self.maxEntries
    ) throws -> (treeHash: String, files: [BuildFileEntry]) {
        let entries = try collectEntries(
            tarData: data, maxExpandedBytes: maxExpandedBytes, maxEntries: maxEntries)
        let sorted = entries.sorted()
        var canonical = Data("v2\n".utf8)
        for entry in sorted {
            let modeOctal = String(format: "%04o", entry.mode)
            canonical.append(
                contentsOf: "\(entry.kind) \(modeOctal) \(entry.path)\0\(entry.digest)\n".utf8)
        }
        let treeHash = try ChunkHash.compute(canonical).value
        let files = sorted.compactMap { entry -> BuildFileEntry? in
            guard entry.kind == "f" else { return nil }
            return BuildFileEntry(path: entry.path, sha256: entry.digest, size: entry.size)
        }
        return (treeHash, files)
    }

    /// Bounded RFC 1952 gzip inflation using Apple's `Compression` framework.
    /// Rejects truncated/corrupt headers and stops immediately if expanded
    /// output would exceed `maxOutputBytes`, preventing decompression bombs.
    static func inflateGzipBounded(
        _ data: Data, maxOutputBytes: Int = defaultMaxGzipExpandedBytes
    ) throws -> Data {
        guard data.count >= 18 else { throw BuildContextHashError.truncated }
        var offset = 0
        guard data[0] == 0x1F, data[1] == 0x8B else {
            throw BuildContextHashError.corrupt("bad gzip magic")
        }
        guard data[2] == 0x08 else {
            throw BuildContextHashError.corrupt("unsupported gzip compression method")
        }
        let flags = data[3]
        guard flags & 0xE0 == 0 else {
            throw BuildContextHashError.corrupt("reserved gzip header flags set")
        }
        offset = 10
        if flags & 0x04 != 0 {  // FEXTRA
            guard offset + 2 <= data.count else { throw BuildContextHashError.truncated }
            let xlen = Int(data[offset]) | (Int(data[offset + 1]) << 8)
            offset += 2
            guard offset + xlen <= data.count else { throw BuildContextHashError.truncated }
            offset += xlen
        }
        if flags & 0x08 != 0 {  // FNAME
            while offset < data.count && data[offset] != 0 { offset += 1 }
            guard offset < data.count else { throw BuildContextHashError.truncated }
            offset += 1
        }
        if flags & 0x10 != 0 {  // FCOMMENT
            while offset < data.count && data[offset] != 0 { offset += 1 }
            guard offset < data.count else { throw BuildContextHashError.truncated }
            offset += 1
        }
        if flags & 0x02 != 0 {  // FHCRC
            guard offset + 2 <= data.count else { throw BuildContextHashError.truncated }
            offset += 2
        }
        // Reserve the trailing 8-byte RFC 1952 trailer (CRC32 + ISIZE).
        guard offset + 8 < data.count else { throw BuildContextHashError.truncated }
        let deflateLen = data.count - offset - 8
        let chunkSize = 64 * 1024
        var output = Data()

        var stream = compression_stream(
            dst_ptr: UnsafeMutablePointer<UInt8>.allocate(capacity: 1), dst_size: 0,
            src_ptr: UnsafePointer<UInt8>(bitPattern: 1)!, src_size: 0, state: nil)
        stream.dst_ptr.deallocate()
        guard
            compression_stream_init(&stream, COMPRESSION_STREAM_DECODE, COMPRESSION_ZLIB)
                == COMPRESSION_STATUS_OK
        else {
            throw BuildContextHashError.corrupt("gzip decoder init failed")
        }
        defer { compression_stream_destroy(&stream) }

        let dstBuffer = UnsafeMutablePointer<UInt8>.allocate(capacity: chunkSize)
        defer { dstBuffer.deallocate() }

        try data.withUnsafeBytes { raw in
            guard let base = raw.bindMemory(to: UInt8.self).baseAddress else {
                throw BuildContextHashError.truncated
            }
            stream.src_ptr = base.advanced(by: offset)
            stream.src_size = deflateLen

            while true {
                let prevSrcSize = stream.src_size
                stream.dst_ptr = dstBuffer
                stream.dst_size = chunkSize
                let status = compression_stream_process(
                    &stream, Int32(COMPRESSION_STREAM_FINALIZE.rawValue))
                let produced = chunkSize - stream.dst_size
                if produced > 0 {
                    if output.count + produced > maxOutputBytes {
                        throw BuildContextHashError.expandedSizeExceeded(
                            UInt64(output.count + produced))
                    }
                    output.append(dstBuffer, count: produced)
                }
                switch status {
                case COMPRESSION_STATUS_OK:
                    if produced == 0 && stream.src_size == prevSrcSize {
                        throw BuildContextHashError.truncated
                    }
                case COMPRESSION_STATUS_END:
                    return
                default:
                    throw BuildContextHashError.corrupt("gzip stream decode failed")
                }
            }
        }

        // Verify RFC 1952 ISIZE (uncompressed length mod 2^32, little-endian).
        let trailerOffset = data.count - 4
        let expectedISize =
            UInt32(data[trailerOffset])
            | (UInt32(data[trailerOffset + 1]) << 8)
            | (UInt32(data[trailerOffset + 2]) << 16)
            | (UInt32(data[trailerOffset + 3]) << 24)
        let actualISize = UInt32(truncatingIfNeeded: output.count)
        guard expectedISize == actualISize else {
            throw BuildContextHashError.corrupt(
                "gzip trailer size mismatch: expected \(expectedISize), got \(actualISize)")
        }
        return output
    }

    private struct CollectedEntry: Comparable {
        let kind: Character
        let mode: Int
        let path: String
        let digest: String
        /// File content bytes (0 for non-files).
        let size: UInt64

        static func < (lhs: CollectedEntry, rhs: CollectedEntry) -> Bool {
            if lhs.path != rhs.path { return lhs.path < rhs.path }
            if lhs.kind != rhs.kind { return lhs.kind < rhs.kind }
            if lhs.mode != rhs.mode { return lhs.mode < rhs.mode }
            return lhs.digest < rhs.digest
        }
    }

    private static func collectEntries(
        tarData data: Data, maxExpandedBytes: UInt64, maxEntries: Int
    ) throws -> [CollectedEntry] {
        guard !data.isEmpty else { throw BuildContextHashError.emptyBody }
        var byPath: [String: CollectedEntry] = [:]
        var symlinks = Set<String>()
        var offset = 0
        var seenEntries = 0
        var totalExpandedBytes: UInt64 = 0
        var pendingLongName: String?
        var pendingLongLink: String?
        var globalPax: [String: String] = [:]
        var pendingPax: [String: String] = [:]

        while true {
            guard offset + blockSize <= data.count else {
                // Trailing partial block: some clients omit the end marker.
                if offset == data.count { break }
                throw BuildContextHashError.truncated
            }
            let header = data[offset..<(offset + blockSize)]
            if header.allSatisfy({ $0 == 0 }) { break }

            let name = readString(header, 0, 100)
            let rawMode = try readOctal(header, 100, 8, context: "mode")
            let headerSize = try readOctal(header, 124, 12, context: "size")
            let typeflag = header[header.startIndex + 156]
            let typeChar: Character =
                typeflag == 0 ? "0" : Character(UnicodeScalar(typeflag))
            var linkName = readString(header, 157, 100)
            let prefix = readString(header, 345, 155)
            var fullName = prefix.isEmpty ? name : prefix + "/" + name

            let isMetaRecord =
                typeChar == "L" || typeChar == "K" || typeChar == "x" || typeChar == "g"

            var size = headerSize
            if !isMetaRecord {
                seenEntries += 1
                guard seenEntries <= maxEntries else { throw BuildContextHashError.tooManyEntries }
                if let long = pendingLongName {
                    fullName = long
                    pendingLongName = nil
                }
                if let longLink = pendingLongLink {
                    linkName = longLink
                    pendingLongLink = nil
                }
                let effectivePax =
                    pendingPax.isEmpty
                    ? globalPax
                    : globalPax.merging(pendingPax) { _, local in local }
                pendingPax.removeAll(keepingCapacity: true)
                if let paxPath = effectivePax["path"] { fullName = paxPath }
                if let paxLink = effectivePax["linkpath"] { linkName = paxLink }
                if let paxSizeText = effectivePax["size"] {
                    guard let paxSize = Int(paxSizeText), paxSize >= 0 else {
                        throw BuildContextHashError.corrupt("bad pax size: \(paxSizeText)")
                    }
                    size = paxSize
                }
            }

            let dataStart = offset + blockSize
            guard size >= 0 else { throw BuildContextHashError.corrupt("negative size") }
            let padded = (size + blockSize - 1) / blockSize * blockSize
            guard dataStart + padded <= data.count else {
                throw BuildContextHashError.truncated
            }

            let normalizedMode = rawMode & 0o7777
            switch typeChar {
            case "L":
                pendingLongName = readLongEntry(data, at: dataStart, size: size)
            case "K":
                pendingLongLink = readLongEntry(data, at: dataStart, size: size)
            case "x":
                let records = try parsePaxRecords(data[dataStart..<(dataStart + size)])
                for (k, v) in records {
                    if v.isEmpty { pendingPax.removeValue(forKey: k) } else { pendingPax[k] = v }
                }
            case "g":
                let records = try parsePaxRecords(data[dataStart..<(dataStart + size)])
                for (k, v) in records {
                    if v.isEmpty { globalPax.removeValue(forKey: k) } else { globalPax[k] = v }
                }
            case "0", "\0", "7":
                guard let path = try normalizeMemberPath(fullName, allowRoot: false) else {
                    throw BuildContextHashError.pathEscapesContext(fullName)
                }
                try ensureNoSymlinkAncestor(path, symlinks: symlinks)
                let (nextTotal, overflow) = totalExpandedBytes.addingReportingOverflow(UInt64(size))
                if overflow || nextTotal > maxExpandedBytes {
                    throw BuildContextHashError.expandedSizeExceeded(overflow ? .max : nextTotal)
                }
                totalExpandedBytes = nextTotal
                let content = data[dataStart..<(dataStart + size)]
                let digest = try ChunkHash.compute(Data(content)).value
                removeDescendantEntries(under: path, from: &byPath, symlinks: &symlinks)
                symlinks.remove(path)
                byPath[path] = CollectedEntry(
                    kind: "f", mode: normalizedMode, path: path, digest: digest, size: UInt64(size))
            case "5":
                if let path = try normalizeMemberPath(fullName, allowRoot: true) {
                    try ensureNoSymlinkAncestor(path, symlinks: symlinks)
                    symlinks.remove(path)
                    byPath[path] = CollectedEntry(
                        kind: "d", mode: normalizedMode, path: path, digest: "", size: 0)
                }
            case "1":
                guard let path = try normalizeMemberPath(fullName, allowRoot: false) else {
                    throw BuildContextHashError.pathEscapesContext(fullName)
                }
                guard let target = try normalizeMemberPath(linkName, allowRoot: false) else {
                    throw BuildContextHashError.pathEscapesContext(linkName)
                }
                try ensureNoSymlinkAncestor(path, symlinks: symlinks)
                try ensureNoSymlinkAncestor(target, symlinks: symlinks)
                removeDescendantEntries(under: path, from: &byPath, symlinks: &symlinks)
                symlinks.remove(path)
                byPath[path] = CollectedEntry(
                    kind: "h", mode: normalizedMode, path: path, digest: target, size: 0)
            case "2":
                guard let path = try normalizeMemberPath(fullName, allowRoot: false) else {
                    throw BuildContextHashError.pathEscapesContext(fullName)
                }
                try ensureNoSymlinkAncestor(path, symlinks: symlinks)
                try validateSymlinkTarget(linkName, at: path)
                removeDescendantEntries(under: path, from: &byPath, symlinks: &symlinks)
                symlinks.insert(path)
                byPath[path] = CollectedEntry(
                    kind: "l", mode: normalizedMode, path: path, digest: linkName, size: 0)
            default:
                throw BuildContextHashError.unsupportedEntryType(String(typeChar))
            }
            offset = dataStart + padded
        }

        return Array(byPath.values)
    }

    private static func parsePaxRecords(_ slice: Data.SubSequence) throws -> [(String, String)] {
        var result: [(String, String)] = []
        var pos = slice.startIndex
        let end = slice.endIndex
        while pos < end {
            guard let spaceIdx = slice[pos..<end].firstIndex(of: 0x20) else {
                throw BuildContextHashError.corrupt("pax record missing space")
            }
            let lenText = String(bytes: slice[pos..<spaceIdx], encoding: .utf8) ?? ""
            guard let recordLen = Int(lenText), recordLen >= 5, pos + recordLen <= end else {
                throw BuildContextHashError.corrupt("bad pax record length: \(lenText)")
            }
            let recordEnd = pos + recordLen
            guard slice[recordEnd - 1] == 0x0A else {
                throw BuildContextHashError.corrupt("pax record missing trailing newline")
            }
            let kvStart = spaceIdx + 1
            let kvEnd = recordEnd - 1
            guard let eqIdx = slice[kvStart..<kvEnd].firstIndex(of: 0x3D) else {
                throw BuildContextHashError.corrupt("pax record missing '='")
            }
            guard let key = String(bytes: slice[kvStart..<eqIdx], encoding: .utf8),
                let value = String(bytes: slice[(eqIdx + 1)..<kvEnd], encoding: .utf8)
            else {
                throw BuildContextHashError.corrupt("non-utf8 pax record")
            }
            result.append((key, value))
            pos = recordEnd
        }
        return result
    }

    private static func normalizeMemberPath(_ raw: String, allowRoot: Bool) throws -> String? {
        guard !raw.contains("\0") else { throw BuildContextHashError.pathEscapesContext(raw) }
        guard !raw.hasPrefix("/") else { throw BuildContextHashError.pathEscapesContext(raw) }
        var segments: [Substring] = []
        for part in raw.split(separator: "/", omittingEmptySubsequences: false) {
            if part.isEmpty || part == "." { continue }
            if part == ".." {
                throw BuildContextHashError.pathEscapesContext(raw)
            }
            segments.append(part)
        }
        if segments.isEmpty {
            if allowRoot { return nil }
            throw BuildContextHashError.pathEscapesContext(raw)
        }
        return segments.joined(separator: "/")
    }

    private static func validateSymlinkTarget(_ target: String, at memberPath: String) throws {
        guard !target.isEmpty, !target.contains("\0"), !target.hasPrefix("/") else {
            throw BuildContextHashError.pathEscapesContext("\(memberPath) -> \(target)")
        }
        var stack = memberPath.split(separator: "/").dropLast().map(String.init)
        for part in target.split(separator: "/", omittingEmptySubsequences: false) {
            if part.isEmpty || part == "." { continue }
            if part == ".." {
                guard !stack.isEmpty else {
                    throw BuildContextHashError.pathEscapesContext("\(memberPath) -> \(target)")
                }
                stack.removeLast()
            } else {
                stack.append(String(part))
            }
        }
    }

    private static func ensureNoSymlinkAncestor(_ path: String, symlinks: Set<String>) throws {
        guard !symlinks.isEmpty else { return }
        var prefix = ""
        let parts = path.split(separator: "/")
        guard parts.count > 1 else { return }
        for part in parts.dropLast() {
            prefix = prefix.isEmpty ? String(part) : "\(prefix)/\(part)"
            if symlinks.contains(prefix) {
                throw BuildContextHashError.pathEscapesContext(
                    "member '\(path)' traverses symlink '\(prefix)'")
            }
        }
    }

    private static func removeDescendantEntries(
        under path: String, from byPath: inout [String: CollectedEntry], symlinks: inout Set<String>
    ) {
        let prefix = path + "/"
        byPath = byPath.filter { !$0.key.hasPrefix(prefix) }
        symlinks = symlinks.filter { !$0.hasPrefix(prefix) }
    }

    private static func readString(_ header: Data.SubSequence, _ offset: Int, _ length: Int) -> String {
        let base = header.startIndex
        let slice = header[(base + offset)..<(base + offset + length)]
        let bytes = slice.prefix(while: { $0 != 0 })
        return String(bytes: bytes, encoding: .utf8) ?? ""
    }

    private static func readOctal(
        _ header: Data.SubSequence, _ offset: Int, _ length: Int, context: String
    ) throws -> Int {
        let base = header.startIndex
        let slice = header[(base + offset)..<(base + offset + length)]
        // Base-256 (bit 7 set) only appears for >8 GB members — never in a
        // build context; reject rather than misparse.
        if let first = slice.first, first & 0x80 != 0 {
            throw BuildContextHashError.corrupt("base-256 \(context)")
        }
        let text =
            String(bytes: slice, encoding: .utf8)?
            .trimmingCharacters(in: .init(charactersIn: "\0 "))
            ?? ""
        guard !text.isEmpty, let value = Int(text, radix: 8) else {
            if text.isEmpty {
                return 0
            }
            throw BuildContextHashError.corrupt("bad octal \(context): \(text)")
        }
        return value
    }

    private static func readLongEntry(_ data: Data, at start: Int, size: Int) -> String {
        guard size > 0, start + size <= data.count else { return "" }
        let bytes = data[start..<(start + size)].prefix(while: { $0 != 0 })
        return String(bytes: bytes, encoding: .utf8) ?? ""
    }
}

/// Injectable filesystem operations for `BuildContextCache` so unit tests can
/// deterministically inject delete, clone, or publish failures.
protocol BuildContextCacheDriver: Sendable {
    func createDirectory(at url: URL) throws
    func cloneDirectory(from src: URL, to dst: URL) -> Bool
    func copyDirectory(from src: URL, to dst: URL) throws
    func moveItem(from src: URL, to dst: URL) throws
    func removeItem(at url: URL) throws
    func touch(entry: URL)
}

struct DefaultBuildContextCacheDriver: BuildContextCacheDriver {
    func createDirectory(at url: URL) throws {
        try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
    }

    func cloneDirectory(from src: URL, to dst: URL) -> Bool {
        cloneDirectoryAPFS(from: src, to: dst)
    }

    func copyDirectory(from src: URL, to dst: URL) throws {
        try FileManager.default.copyItem(at: src, to: dst)
    }

    func moveItem(from src: URL, to dst: URL) throws {
        try FileManager.default.moveItem(at: src, to: dst)
    }

    func removeItem(at url: URL) throws {
        try FileManager.default.removeItem(at: url)
    }

    func touch(entry: URL) {
        try? FileManager.default.setAttributes(
            [.modificationDate: Date()], ofItemAtPath: entry.path)
    }
}

/// Per-entry metadata surfaced to `GET /system/df` (`BuildCache`).
struct BuildContextCacheEntryInfo: Sendable {
    let id: String
    let sizeBytes: UInt64
    let createdAt: Date
    let lastUsedAt: Date
    let inUse: Bool
    let shared: Bool
}

/// Honest result of `POST /build/prune` against `BuildContextCache`.
struct BuildContextPruneResult: Sendable {
    let cachesDeleted: [String]
    let spaceReclaimed: UInt64
}

/// Generation-consistent producer snapshot of `BuildContextCache` state.
struct BuildContextCacheSnapshot: Sendable {
    let generation: UInt64
    let entries: Int
    /// Sum of path-logical bytes across retained entries (the unified cap basis).
    let logicalBytes: UInt64
    let capBytes: UInt64
    let pinned: Int
    /// Cumulative path-logical bytes of entries confirmed unlinked during
    /// eviction (distinct from physical APFS free-space recovery).
    let reclaimedLogicalBytes: UInt64
    let measuredAt: Date
    let entryLogicalBytes: [String: UInt64]
}

/// LRU-capped on-disk store of extracted build contexts keyed by tree-hash.
///
/// Layout: `<root>/<tree-hash>/context/` + `<root>/<tree-hash>/manifest.json`.
/// All budget accounting (insert, re-store, evict, restart reconciliation) uses
/// one unified basis: path-logical bytes (`BuildCacheStore.capBasisBytes`).
/// Entries are staged in a hidden sibling directory and promoted atomically;
/// budgets adjust only after confirmed filesystem operations succeed.
actor BuildContextCache {
    /// Standard location, honoring `MICROPOD_BUILD_CACHE_*` (see
    /// `BuildCacheStore`).
    static func standard() -> BuildContextCache {
        BuildContextCache(
            root: BuildCacheStore.standardRoot(), maxBytes: BuildCacheStore.capBytes(),
            disabled: BuildCacheStore.disabled())
    }

    let root: URL
    private let leasesDir: URL
    private let maxBytes: UInt64
    private let disabled: Bool
    private let driver: any BuildContextCacheDriver
    private var inUse: [String: Int] = [:]
    /// Open shared `flock(LOCK_SH)` file descriptors per checked-out treeHash so
    /// sibling processes and concurrent evictors/pruners observe active leases
    /// across process boundaries and kernel-release automatically on crash (#212).
    private var leaseFDs: [String: Int32] = [:]
    private var entrySizes: [String: UInt64] = [:]
    private var generation: UInt64 = 0
    private var reclaimedLogicalBytes: UInt64 = 0

    private var indexedBytes: UInt64 {
        entrySizes.values.reduce(0) { $0 &+ $1 }
    }

    init(
        root: URL, maxBytes: UInt64 = 5 << 30, disabled: Bool = false,
        driver: any BuildContextCacheDriver = DefaultBuildContextCacheDriver()
    ) {
        self.root = root
        self.leasesDir = root.appendingPathComponent(".leases", isDirectory: true)
        self.maxBytes = maxBytes
        self.disabled = disabled
        self.driver = driver
        try? driver.createDirectory(at: root)
        try? driver.createDirectory(at: leasesDir)
        Self.cleanupOrphanedStagingDirs(root: root)
        self.entrySizes = Self.scanEntrySizes(root: root)
    }

    deinit {
        for fd in leaseFDs.values {
            _ = Darwin.close(fd)
        }
    }

    var isDisabled: Bool { disabled }

    /// Clone the cached entry to `dest` (which must not contain live data —
    /// an empty dir is removed first) and pin it (in-process + advisory flock
    /// lease). Returns false on any miss or clone failure; the caller then
    /// takes the stage-from-scratch path. Every `true` return must be paired
    /// with `release(_:)`.
    func checkout(treeHash: String, dest: URL) -> Bool {
        guard !disabled, isHexDigest(treeHash) else { return false }
        let entry = root.appendingPathComponent(treeHash, isDirectory: true)
        let context = entry.appendingPathComponent("context", isDirectory: true)
        var isDir: ObjCBool = false
        guard FileManager.default.fileExists(atPath: context.path, isDirectory: &isDir),
            isDir.boolValue
        else { return false }
        // Acquire a shared cross-process flock lease BEFORE cloning so a
        // sibling process cannot evict/prune this entry mid-clone.
        let acquiredNewFD: Int32?
        if leaseFDs[treeHash] == nil {
            guard let fd = Self.acquireSharedLease(leasesDir: leasesDir, treeHash: treeHash) else {
                return false
            }
            acquiredNewFD = fd
        } else {
            acquiredNewFD = nil
        }
        // Re-verify context still exists after taking the lease (guards race
        // with a concurrent pruner that finished just before LOCK_SH succeeded).
        guard FileManager.default.fileExists(atPath: context.path, isDirectory: &isDir),
            isDir.boolValue
        else {
            if let fd = acquiredNewFD { _ = Darwin.close(fd) }
            return false
        }
        if FileManager.default.fileExists(atPath: dest.path) {
            try? driver.removeItem(at: dest)
        }
        try? driver.createDirectory(at: dest.deletingLastPathComponent())
        guard driver.cloneDirectory(from: context, to: dest) else {
            if let fd = acquiredNewFD { _ = Darwin.close(fd) }
            return false
        }
        if let fd = acquiredNewFD {
            leaseFDs[treeHash] = fd
        }
        inUse[treeHash, default: 0] += 1
        driver.touch(entry: entry)
        return true
    }

    func release(_ treeHash: String) {
        guard let count = inUse[treeHash] else { return }
        if count <= 1 {
            inUse.removeValue(forKey: treeHash)
            if let fd = leaseFDs.removeValue(forKey: treeHash) {
                _ = Darwin.close(fd)
            }
        } else {
            inUse[treeHash] = count - 1
        }
    }

    /// Backfill a missing manifest (entries retained before manifests
    /// existed). Never overwrites: first writer wins, keeping the method
    /// idempotent under concurrent identical builds.
    func ensureManifest(treeHash: String, files: [BuildFileEntry], tarBytes: Int) {
        guard !disabled, isHexDigest(treeHash) else { return }
        let entry = root.appendingPathComponent(treeHash, isDirectory: true)
        let manifestURL = entry.appendingPathComponent("manifest.json")
        guard !FileManager.default.fileExists(atPath: manifestURL.path) else { return }
        let context = entry.appendingPathComponent("context", isDirectory: true)
        let logicalBytes =
            !files.isEmpty
            ? files.reduce(0) { $0 &+ $1.size }
            : BuildCacheStore.directoryLogicalBytes(context)
        let allocatedBytes = BuildCacheStore.directoryAllocatedBytes(context)
        let manifest = BuildManifest(
            treeHash: treeHash, files: files, tarBytes: tarBytes,
            logicalBytes: logicalBytes, allocatedBytes: allocatedBytes)
        guard let data = try? JSONEncoder().encode(manifest) else { return }
        do {
            try data.write(to: manifestURL, options: .atomic)
            entrySizes[treeHash] = logicalBytes
            generation &+= 1
        } catch {
            fputs("[shim] build context manifest backfill failed for \(treeHash.prefix(12)): \(error)\n", stderr)
        }
    }

    /// Atomically stage and publish an extracted `contextDir` under `treeHash`
    /// (safely replacing any previous entry without losing it on failure and
    /// without double-counting concurrent same-hash stores), then evict
    /// oldest-first back under the path-logical byte cap.
    func store(treeHash: String, contextDir: URL, tarBytes: Int, files: [BuildFileEntry] = []) {
        guard !disabled, isHexDigest(treeHash) else { return }
        let entry = root.appendingPathComponent(treeHash, isDirectory: true)
        let staging = root.appendingPathComponent(
            ".staging-\(treeHash)-\(UUID().uuidString)", isDirectory: true)
        let stagingContext = staging.appendingPathComponent("context", isDirectory: true)
        var stagedMoved = false
        defer {
            if !stagedMoved {
                try? FileManager.default.removeItem(at: staging)
            }
        }
        do {
            try driver.createDirectory(at: root)
            try driver.createDirectory(at: staging)
            // CoW clone keeps the retain itself O(1); fall back to a copy so
            // a non-APFS builds volume still caches correctly.
            if !driver.cloneDirectory(from: contextDir, to: stagingContext) {
                try driver.copyDirectory(from: contextDir, to: stagingContext)
            }
            let logicalBytes =
                !files.isEmpty
                ? files.reduce(0) { $0 &+ $1.size }
                : BuildCacheStore.directoryLogicalBytes(stagingContext)
            let allocatedBytes = BuildCacheStore.directoryAllocatedBytes(stagingContext)
            let manifest = BuildManifest(
                treeHash: treeHash, files: files, tarBytes: tarBytes,
                logicalBytes: logicalBytes, allocatedBytes: allocatedBytes)
            let manifestData = try JSONEncoder().encode(manifest)
            try manifestData.write(
                to: staging.appendingPathComponent("manifest.json"), options: .atomic)

            if FileManager.default.fileExists(atPath: entry.path) {
                let backup = root.appendingPathComponent(
                    ".replacing-\(treeHash)-\(UUID().uuidString)", isDirectory: true)
                try driver.moveItem(from: entry, to: backup)
                do {
                    try driver.moveItem(from: staging, to: entry)
                    stagedMoved = true
                } catch {
                    try? driver.moveItem(from: backup, to: entry)
                    throw error
                }
                do {
                    try driver.removeItem(at: backup)
                } catch {
                    fputs(
                        "[shim] build context backup cleanup failed for \(treeHash.prefix(12)): \(error)\n",
                        stderr)
                }
            } else {
                try driver.moveItem(from: staging, to: entry)
                stagedMoved = true
            }

            // Authoritative map update: re-storing or concurrently inserting
            // the same hash replaces its single entry rather than double-counting.
            entrySizes[treeHash] = logicalBytes
            generation &+= 1
            driver.touch(entry: entry)
            evictIfNeeded()
            fputs(
                "[shim] build context cached \(treeHash.prefix(12)) (\(logicalBytes) logical bytes extracted from \(tarBytes) tar bytes, \(files.count) files)\n",
                stderr)
        } catch {
            fputs("[shim] build context store failed for \(treeHash.prefix(12)): \(error)\n", stderr)
        }
    }

    func entryCount() -> Int {
        entrySizes.count
    }

    func stats() -> (entries: Int, bytes: UInt64, pinned: Int) {
        (entrySizes.count, indexedBytes, inUse.count)
    }

    func snapshot() -> BuildContextCacheSnapshot {
        BuildContextCacheSnapshot(
            generation: generation,
            entries: entrySizes.count,
            logicalBytes: indexedBytes,
            capBytes: maxBytes,
            pinned: inUse.count,
            reclaimedLogicalBytes: reclaimedLogicalBytes,
            measuredAt: Date(),
            entryLogicalBytes: entrySizes)
    }

    /// List retained cache entries with size, timestamps, and live lease status
    /// for `GET /system/df` (`BuildCache`).
    func listEntries() -> [BuildContextCacheEntryInfo] {
        guard !disabled else { return [] }
        let contents =
            (try? FileManager.default.contentsOfDirectory(
                at: root,
                includingPropertiesForKeys: [.creationDateKey, .contentModificationDateKey],
                options: .skipsHiddenFiles)) ?? []
        var result: [BuildContextCacheEntryInfo] = []
        for url in contents {
            let hash = url.lastPathComponent
            guard !hash.hasPrefix("."), isHexDigest(hash) else { continue }
            let values = try? url.resourceValues(forKeys: [.creationDateKey, .contentModificationDateKey])
            let mtime = values?.contentModificationDate ?? Date()
            let ctime = values?.creationDate ?? mtime
            let bytes = entrySizes[hash] ?? BuildCacheStore.capBasisBytes(entry: url)
            let leased = (inUse[hash] ?? 0) > 0 || Self.isExternallyLeased(leasesDir: leasesDir, treeHash: hash)
            result.append(
                BuildContextCacheEntryInfo(
                    id: hash, sizeBytes: bytes, createdAt: ctime, lastUsedAt: mtime,
                    inUse: leased, shared: false))
        }
        return result.sorted { $0.lastUsedAt > $1.lastUsedAt }
    }

    /// Reclaim unpinned build-context cache entries (honoring `keepStorage`,
    /// `until`, and cross-process advisory `flock` leases).
    func prune(all: Bool = true, keepStorage: UInt64? = nil, until: Date? = nil) -> BuildContextPruneResult {
        _ = all
        guard !disabled else { return BuildContextPruneResult(cachesDeleted: [], spaceReclaimed: 0) }
        // Refresh in-memory map against disk so entries written by sibling processes are visible.
        entrySizes = Self.scanEntrySizes(root: root)
        let targetBytes = keepStorage ?? 0
        let contents =
            (try? FileManager.default.contentsOfDirectory(
                at: root, includingPropertiesForKeys: [.contentModificationDateKey],
                options: .skipsHiddenFiles)) ?? []
        let entries =
            contents
            .compactMap { url -> (URL, Date)? in
                let name = url.lastPathComponent
                guard !name.hasPrefix("."), isHexDigest(name) else { return nil }
                let date =
                    (try? url.resourceValues(forKeys: [.contentModificationDateKey]))
                    .flatMap { $0.contentModificationDate } ?? .distantPast
                return (url, date)
            }
            .sorted { $0.1 < $1.1 }

        var deleted: [String] = []
        var reclaimed: UInt64 = 0
        for (url, mtime) in entries {
            if keepStorage != nil, indexedBytes <= targetBytes { break }
            if let until, mtime >= until { continue }
            let hash = url.lastPathComponent
            if (inUse[hash] ?? 0) > 0 { continue }
            guard let lockFD = Self.tryAcquireExclusiveLease(leasesDir: leasesDir, treeHash: hash) else {
                continue
            }
            defer { _ = Darwin.close(lockFD) }
            let bytes = entrySizes[hash] ?? BuildCacheStore.capBasisBytes(entry: url)
            do {
                try driver.removeItem(at: url)
                try? FileManager.default.removeItem(at: Self.leasePath(leasesDir: leasesDir, treeHash: hash))
                entrySizes.removeValue(forKey: hash)
                reclaimed &+= bytes
                reclaimedLogicalBytes &+= bytes
                generation &+= 1
                deleted.append(hash)
            } catch {
                fputs("[shim] build context prune failed for \(hash.prefix(12)): \(error)\n", stderr)
            }
        }
        return BuildContextPruneResult(cachesDeleted: deleted, spaceReclaimed: reclaimed)
    }

    // MARK: - Private

    private func evictIfNeeded() {
        guard indexedBytes > maxBytes else { return }
        let contents =
            (try? FileManager.default.contentsOfDirectory(
                at: root, includingPropertiesForKeys: [.contentModificationDateKey],
                options: .skipsHiddenFiles)) ?? []
        let entries =
            contents
            .compactMap { url -> (URL, Date)? in
                let name = url.lastPathComponent
                guard !name.hasPrefix("."), isHexDigest(name) else { return nil }
                let date =
                    (try? url.resourceValues(forKeys: [.contentModificationDateKey]))
                    .flatMap { $0.contentModificationDate } ?? .distantPast
                return (url, date)
            }
            .sorted { $0.1 < $1.1 }
        for (url, _) in entries {
            if indexedBytes <= maxBytes { break }
            let hash = url.lastPathComponent
            if (inUse[hash] ?? 0) > 0 { continue }
            guard let lockFD = Self.tryAcquireExclusiveLease(leasesDir: leasesDir, treeHash: hash) else {
                continue
            }
            defer { _ = Darwin.close(lockFD) }
            let bytes = entrySizes[hash] ?? BuildCacheStore.capBasisBytes(entry: url)
            do {
                try driver.removeItem(at: url)
                try? FileManager.default.removeItem(at: Self.leasePath(leasesDir: leasesDir, treeHash: hash))
                entrySizes.removeValue(forKey: hash)
                reclaimedLogicalBytes &+= bytes
                generation &+= 1
                fputs(
                    "[shim] build context evicted \(hash.prefix(12)) (\(bytes) logical bytes)\n",
                    stderr)
            } catch {
                fputs(
                    "[shim] build context eviction failed for \(hash.prefix(12)): \(error)\n",
                    stderr)
            }
        }
        if indexedBytes > maxBytes {
            fputs(
                "[shim] build context cache over cap (\(indexedBytes) > \(maxBytes)): remaining entries pinned or could not be removed\n",
                stderr)
        }
    }

    private static func leasePath(leasesDir: URL, treeHash: String) -> URL {
        leasesDir.appendingPathComponent("\(treeHash).lock")
    }

    private static func acquireSharedLease(leasesDir: URL, treeHash: String) -> Int32? {
        try? FileManager.default.createDirectory(at: leasesDir, withIntermediateDirectories: true)
        let path = leasePath(leasesDir: leasesDir, treeHash: treeHash).path
        let fd = Darwin.open(path, O_CREAT | O_RDWR | O_CLOEXEC, 0o600)
        guard fd >= 0 else { return nil }
        if flock(fd, LOCK_SH | LOCK_NB) == 0 {
            return fd
        }
        _ = Darwin.close(fd)
        return nil
    }

    private static func tryAcquireExclusiveLease(leasesDir: URL, treeHash: String) -> Int32? {
        try? FileManager.default.createDirectory(at: leasesDir, withIntermediateDirectories: true)
        let path = leasePath(leasesDir: leasesDir, treeHash: treeHash).path
        let fd = Darwin.open(path, O_CREAT | O_RDWR | O_CLOEXEC, 0o600)
        guard fd >= 0 else { return nil }
        if flock(fd, LOCK_EX | LOCK_NB) == 0 {
            return fd
        }
        _ = Darwin.close(fd)
        return nil
    }

    private static func isExternallyLeased(leasesDir: URL, treeHash: String) -> Bool {
        let path = leasePath(leasesDir: leasesDir, treeHash: treeHash).path
        guard FileManager.default.fileExists(atPath: path) else { return false }
        let fd = Darwin.open(path, O_RDWR | O_CLOEXEC, 0o600)
        guard fd >= 0 else { return false }
        defer { _ = Darwin.close(fd) }
        return flock(fd, LOCK_EX | LOCK_NB) != 0
    }

    /// Remove `.staging-*` and `.replacing-*` directories abandoned by a prior
    /// process crash (startup recovery for #212).
    private static func cleanupOrphanedStagingDirs(root: URL) {
        guard
            let contents = try? FileManager.default.contentsOfDirectory(
                at: root, includingPropertiesForKeys: nil, options: [])
        else { return }
        for url in contents {
            let name = url.lastPathComponent
            if name.hasPrefix(".staging-") || name.hasPrefix(".replacing-") {
                try? FileManager.default.removeItem(at: url)
            }
        }
    }

    private static func scanEntrySizes(root: URL) -> [String: UInt64] {
        guard
            let contents = try? FileManager.default.contentsOfDirectory(
                at: root, includingPropertiesForKeys: [.isDirectoryKey], options: .skipsHiddenFiles)
        else { return [:] }
        var sizes: [String: UInt64] = [:]
        for url in contents {
            let name = url.lastPathComponent
            guard !name.hasPrefix("."), isHexDigest(name) else { continue }
            sizes[name] = BuildCacheStore.capBasisBytes(entry: url)
        }
        return sizes
    }
}

private func isHexDigest(_ text: String) -> Bool {
    text.count == 64 && text.allSatisfy { $0.isHexDigit }
}

/// APFS directory `clonefile(2)` via libc (the Swift import is missing, same
/// as `SharedView`). One syscall, CoW whole tree. Returns false on any
/// failure (different volume, non-APFS) so callers fall back to copy/extract.
private func cloneDirectoryAPFS(from src: URL, to dst: URL) -> Bool {
    var success = false
    src.withUnsafeFileSystemRepresentation { srcPtr in
        dst.withUnsafeFileSystemRepresentation { dstPtr in
            guard let s = srcPtr, let d = dstPtr else { return }
            success = clonefile(s, d, 0) == 0
        }
    }
    return success
}

private nonisolated(unsafe) let clonefile:
    @convention(c) (UnsafePointer<CChar>?, UnsafePointer<CChar>?, UInt32) -> Int32 = {
        typealias CloneFn =
            @convention(c) (
                UnsafePointer<CChar>?, UnsafePointer<CChar>?, UInt32
            ) -> Int32
        guard let handle = dlopen(nil, RTLD_NOW),
            let sym = dlsym(handle, "clonefile")
        else {
            let fallback: CloneFn = { _, _, _ in -1 }
            return fallback
        }
        return unsafeBitCast(sym, to: CloneFn.self)
    }()
