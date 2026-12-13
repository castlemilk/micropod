import Compression
import CryptoKit
import Darwin
import Foundation

/// Content-addressed chunk store backed by the host filesystem.
///
/// Each chunk is a single file at `root/<sha256>` — the hash IS the
/// filename, so dedup is implicit and free. APFS gives us free CoW across
/// hardlinks to the same chunk file (and `clonefile` for cheap per-view
/// copies).
///
/// Transcoding (Cloudflare Cache-Transcoding pattern): when enabled, eligible
/// blocks are stored LZ4-compressed behind a self-describing frame
/// ("MCZ1" magic + original size). Filenames stay `sha256(identity bytes)`,
/// so addressing and dedup are untouched by the representation — and files
/// without the magic (legacy, or incompressible blocks stored as-is) always
/// read back transparently. The frame is the storage encoding marker: tiers
/// and restarts never double-encode and never need a sidecar.
public final class ChunkStore: @unchecked Sendable {
    public let root: URL
    public let blockSize: Int
    /// Store LZ4 frames for eligible blocks. Defaults to enabled; set
    /// `MICROPOD_SHAREDFS_TRANSCODE=0` to disable.
    public let transcodeEnabled: Bool

    /// Minimum block size worth transcoding (Cloudflare's 4 KiB rule: below
    /// this the per-object overhead exceeds the saving).
    public static let transcodeMinBytes = 4096
    /// Store the frame only when it saves at least this fraction (0.9 =
    /// 10%+). Incompressible blocks (media, archives) stay identity.
    public static let transcodeMaxRatio = 0.9

    // MARK: - Indexed metadata (no `du`)
    private let lock = NSLock()
    private var _indexedSize: UInt64 = 0
    /// Stored (on-disk) bytes per chunk — what the cap accounts.
    private var sizes: [String: UInt64] = [:]
    /// Identity (logical) bytes per chunk — what serves would read.
    /// Equals stored size for identity/plain chunks.
    private var contentSizes: [String: UInt64] = [:]
    private var atimes: [String: Date] = [:]
    private var diskAtimes: [String: Date] = [:]
    private var refCounts: [String: Int] = [:]

    /// Minimum interval between persisting chunk atime updates to disk via
    /// `setAttributes(.modificationDate)`. In-memory `atimes` always updates
    /// immediately; debouncing disk mtime writes avoids APFS metadata write
    /// storms and fseventsd churn during read-heavy cache probes.
    private static let diskAtimePersistInterval: TimeInterval = 15 * 60

    /// Synchronous indexed size — sum of chunk file sizes via metadata, no filesystem `du`.
    public var indexedSize: UInt64 {
        lock.lock()
        defer { lock.unlock() }
        return _indexedSize
    }

    /// Bytes transcoding saved (identity total minus stored total for
    /// compressed chunks). Zero when disabled or on incompressible data.
    public var transcodedBytesSaved: UInt64 {
        lock.lock()
        defer { lock.unlock() }
        var saved: UInt64 = 0
        for (key, content) in contentSizes {
            if let stored = sizes[key], content > stored {
                saved += content - stored
            }
        }
        return saved
    }

    /// Chunks currently stored as LZ4 frames.
    public var transcodedChunks: Int {
        lock.lock()
        defer { lock.unlock() }
        var count = 0
        for (key, content) in contentSizes {
            if content > (sizes[key] ?? content) { count += 1 }
        }
        return count
    }

    /// Alias for daemon integration (`sharedCacheSize` via store index).
    public var sharedCacheSize: UInt64 { indexedSize }

    public init(root: URL, blockSize: Int = 256 * 1024, transcodeEnabled: Bool? = nil) throws {
        self.root = root
        self.blockSize = blockSize
        if let transcodeEnabled {
            self.transcodeEnabled = transcodeEnabled
        } else {
            let env = ProcessInfo.processInfo.environment["MICROPOD_SHAREDFS_TRANSCODE"]?.lowercased()
            self.transcodeEnabled = env != "0" && env != "false" && env != "off"
        }
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        rebuildIndex()
    }

    private func rebuildIndex() {
        guard let names = try? FileManager.default.contentsOfDirectory(atPath: root.path) else { return }
        var total: UInt64 = 0
        var newSizes: [String: UInt64] = [:]
        var newContent: [String: UInt64] = [:]
        var newAtimes: [String: Date] = [:]
        for name in names {
            let url = root.appendingPathComponent(name)
            var isDir: ObjCBool = false
            guard FileManager.default.fileExists(atPath: url.path, isDirectory: &isDir), !isDir.boolValue else {
                continue
            }
            // Only 64-char hex chunk names are part of index; ignore others.
            guard name.count == 64 else { continue }
            let attrs = try? FileManager.default.attributesOfItem(atPath: url.path)
            let size = (attrs?[.size] as? UInt64) ?? UInt64((attrs?[.size] as? Int) ?? 0)
            // Prefer stored atime if we have it, else use file modification date or now.
            let mtime = (attrs?[.modificationDate] as? Date) ?? Date()
            newSizes[name] = size
            // Recover logical size for framed chunks from the frame header;
            // legacy/plain chunks are their own size.
            newContent[name] = Self.framedContentSize(at: url) ?? size
            newAtimes[name] = mtime
            total += size
        }
        lock.lock()
        self.sizes = newSizes
        self.contentSizes = newContent
        self.atimes = newAtimes
        self.diskAtimes = newAtimes
        self._indexedSize = total
        // refCounts start at 0; daemon increments for pinned views.
        lock.unlock()
    }

    // MARK: - Transcoding (LZ4 frames)

    public enum TranscodeError: Error, Sendable {
        case corruptFrame(String)
        case checksumMismatch(expected: ChunkHash, actual: ChunkHash)
        case concurrentSourceModification(URL)
    }

    public enum MaterialiseEntry: Sendable, Equatable {
        /// A regular file (including zero-byte files when `hashes` is empty).
        case regularFile(hashes: [ChunkHash], expectedDigest: ChunkHash? = nil)
        /// Explicit deletion marker (removes `target` if present).
        case tombstone
    }

    /// Frame magic + version:
    /// - `MCZ1` + BE u32 identity size + LZ4 compressed bytes
    /// - `MCZ0` + BE u32 identity size + raw identity bytes (used when an
    ///   uncompressed payload >= 8 bytes begins with `MCZ1` or `MCZ0` so it
    ///   can never collide with a compressed frame header).
    static let frameMagic = Data("MCZ1".utf8)
    static let rawEscapeMagic = Data("MCZ0".utf8)
    static let frameHeaderSize = 8
    /// Hard upper bound on decoded chunk allocation to stop corrupt headers
    /// from triggering multi-gigabyte allocations.
    static let defaultMaxDecodedChunkBytes = 16 << 20

    private var maxDecodedBytes: Int {
        max(blockSize, Self.defaultMaxDecodedChunkBytes)
    }

    /// Identity size recorded in a framed file, or nil when not framed.
    /// Reads 8 bytes; used by rebuild (no full reads) and guarded by open
    /// failure (missing file → nil, caller decides).
    static func framedContentSize(at url: URL) -> UInt64? {
        guard let handle = try? FileHandle(forReadingFrom: url) else { return nil }
        defer { try? handle.close() }
        guard let header = try? handle.read(upToCount: frameHeaderSize),
            header.count == frameHeaderSize,
            header.prefix(4) == frameMagic || header.prefix(4) == rawEscapeMagic
        else { return nil }
        var size: UInt32 = 0
        _ = withUnsafeMutableBytes(of: &size) { header.copyBytes(to: $0, from: 4..<8) }
        return UInt64(UInt32(bigEndian: size))
    }

    /// Wrap a raw block in an unambiguous `MCZ0` escape frame whenever its
    /// bytes would otherwise look like a framed chunk header.
    static func encodeStoredPayload(_ block: Data, compressed: Data?) -> Data {
        if let compressed { return compressed }
        if block.count >= frameHeaderSize,
            block.prefix(4) == frameMagic || block.prefix(4) == rawEscapeMagic
        {
            var framed = Data(capacity: frameHeaderSize + block.count)
            framed.append(rawEscapeMagic)
            var be = UInt32(block.count).bigEndian
            withUnsafeBytes(of: &be) { framed.append(contentsOf: $0) }
            framed.append(block)
            return framed
        }
        return block
    }

    /// Frame eligible identity bytes, or return nil to store as-is
    /// (too small, incompressible, or transcoding disabled).
    func transcodeEncode(_ block: Data) -> Data? {
        guard transcodeEnabled, block.count >= Self.transcodeMinBytes else { return nil }
        let bound = block.count + block.count / 255 + 16
        var output = Data(count: bound)
        let encoded: Int = output.withUnsafeMutableBytes { dst in
            block.withUnsafeBytes { src in
                guard let d = dst.baseAddress, let s = src.baseAddress else { return 0 }
                return compression_encode_buffer(
                    d.assumingMemoryBound(to: UInt8.self), bound,
                    s.assumingMemoryBound(to: UInt8.self), block.count,
                    nil, COMPRESSION_LZ4)
            }
        }
        guard encoded > 0 else { return nil }
        var framed = Data()
        framed.append(Self.frameMagic)
        var be = UInt32(block.count).bigEndian
        withUnsafeBytes(of: &be) { framed.append(contentsOf: $0) }
        framed.append(output.prefix(encoded))
        guard Double(framed.count) < Double(block.count) * Self.transcodeMaxRatio else { return nil }
        return framed
    }

    /// Restore identity bytes: framed payloads decode with a strict allocation
    /// cap, escaped raw frames (`MCZ0`) unwrap unambiguously, and legacy
    /// unframed blocks pass through. Throws on corrupt frames or oversized
    /// declared lengths without unbounded allocation.
    static func transcodeDecode(_ stored: Data, maxBytes: Int = defaultMaxDecodedChunkBytes) throws -> Data {
        guard stored.count >= frameHeaderSize else {
            return stored
        }
        let prefix = stored.prefix(4)
        if prefix == rawEscapeMagic {
            var rawSize: UInt32 = 0
            _ = withUnsafeMutableBytes(of: &rawSize) { stored.copyBytes(to: $0, from: 4..<8) }
            let contentSize = Int(UInt32(bigEndian: rawSize))
            let payloadCount = stored.count - frameHeaderSize
            guard contentSize > 0, contentSize <= maxBytes, contentSize == payloadCount else {
                throw TranscodeError.corruptFrame(
                    "bad raw escape size \(contentSize) (payload \(payloadCount), cap \(maxBytes))")
            }
            return stored.subdata(in: frameHeaderSize..<stored.count)
        }
        guard prefix == frameMagic else {
            return stored
        }
        var size: UInt32 = 0
        _ = withUnsafeMutableBytes(of: &size) { stored.copyBytes(to: $0, from: 4..<8) }
        let contentSize = Int(UInt32(bigEndian: size))
        guard contentSize > 0, contentSize <= maxBytes else {
            throw TranscodeError.corruptFrame("bad content size \(contentSize) (cap \(maxBytes))")
        }
        var output = Data(count: contentSize)
        let decoded: Int = output.withUnsafeMutableBytes { dst in
            stored.withUnsafeBytes { src in
                guard let d = dst.baseAddress, let s = src.baseAddress else { return 0 }
                return compression_decode_buffer(
                    d.assumingMemoryBound(to: UInt8.self), contentSize,
                    s.assumingMemoryBound(to: UInt8.self).advanced(by: frameHeaderSize),
                    stored.count - frameHeaderSize,
                    nil, COMPRESSION_LZ4)
            }
        }
        guard decoded == contentSize else {
            throw TranscodeError.corruptFrame("decoded \(decoded) of \(contentSize)")
        }
        return output
    }

    /// Read one chunk back as identity bytes (decode if framed) and verify its
    /// SHA-256 against the requested `hash`.
    func readBlock(_ hash: ChunkHash) throws -> Data {
        let data = try Data(contentsOf: chunkPath(hash), options: .mappedIfSafe)
        let decoded = try Self.transcodeDecode(data, maxBytes: maxDecodedBytes)
        let actual = try ChunkHash.compute(decoded)
        guard actual == hash else {
            throw TranscodeError.checksumMismatch(expected: hash, actual: actual)
        }
        return decoded
    }

    private func persistBlock(
        _ block: Data, writeChunk: ((Data, URL) throws -> Void)? = nil
    ) throws -> ChunkHash {
        let hash = try ChunkHash.compute(block)
        let path = chunkPath(hash)
        let exists = FileManager.default.fileExists(atPath: path.path)
        if !exists {
            // Transcode when eligible; escape raw blocks that start with our
            // frame magic so filenames stay identity hashes without ambiguity.
            let payload = Self.encodeStoredPayload(block, compressed: transcodeEncode(block))
            if let writeChunk {
                try writeChunk(payload, path)
            } else {
                try payload.write(to: path, options: .atomic)
            }
            let stored = UInt64(payload.count)
            let now = Date()
            lock.lock()
            sizes[hash.value] = stored
            contentSizes[hash.value] = UInt64(block.count)
            atimes[hash.value] = now
            diskAtimes[hash.value] = now
            _indexedSize += stored
            lock.unlock()
            // Persist atime via mtime for rebuild after restart.
            try? FileManager.default.setAttributes([.modificationDate: now], ofItemAtPath: path.path)
        } else {
            // Bump atime for LRU on dedup hit; debounce APFS mtime persistence.
            let now = Date()
            var shouldPersist = false
            lock.lock()
            atimes[hash.value] = now
            if let lastDisk = diskAtimes[hash.value] {
                if now.timeIntervalSince(lastDisk) >= Self.diskAtimePersistInterval {
                    diskAtimes[hash.value] = now
                    shouldPersist = true
                }
            } else {
                diskAtimes[hash.value] = now
                shouldPersist = true
            }
            // Ensure size is tracked if rebuild missed it.
            if sizes[hash.value] == nil {
                let attrs = try? FileManager.default.attributesOfItem(atPath: path.path)
                let size = (attrs?[.size] as? UInt64) ?? UInt64(block.count)
                sizes[hash.value] = size
                contentSizes[hash.value] = UInt64(block.count)
                _indexedSize += size
            }
            lock.unlock()
            if shouldPersist {
                try? FileManager.default.setAttributes([.modificationDate: now], ofItemAtPath: path.path)
            }
        }
        return hash
    }

    /// Ingest a file's bytes, returning the ordered list of chunk hashes that
    /// now represent it. Idempotent: re-ingesting the same bytes is cheap (each
    /// block hashes to an existing chunk).
    public func ingest(_ data: Data) throws -> [ChunkHash] {
        try ingest(data, writeChunk: nil)
    }

    func ingest(_ data: Data, writeChunk: ((Data, URL) throws -> Void)?) throws -> [ChunkHash] {
        guard !data.isEmpty else { return [] }
        var hashes: [ChunkHash] = []
        var offset = 0
        while offset < data.count {
            let end = min(offset + blockSize, data.count)
            let block = data.subdata(in: offset..<end)
            hashes.append(try persistBlock(block, writeChunk: writeChunk))
            offset = end
        }
        return hashes
    }

    /// Legacy materialisation API: empty `hashes` deletes `target`, non-empty
    /// `hashes` stages verified chunks to a sibling temporary file and renames
    /// atomically so an existing `target` survives any failure intact.
    @discardableResult
    public func materialise(_ hashes: [ChunkHash], into target: URL) throws -> Bool {
        if hashes.isEmpty {
            try materialise(.tombstone, into: target)
            return true
        }
        try materialise(.regularFile(hashes: hashes), into: target)
        return true
    }

    /// Explicit versioned materialisation distinguishing zero-byte regular
    /// files from deletion tombstones, staging verified bytes to a sibling
    /// temporary file and promoting atomically via `rename(2)`.
    public func materialise(_ entry: MaterialiseEntry, into target: URL, durable: Bool = false) throws {
        switch entry {
        case .tombstone:
            if FileManager.default.fileExists(atPath: target.path) {
                try FileManager.default.removeItem(at: target)
                if durable { syncFileOrDirectory(target.deletingLastPathComponent()) }
            }
        case .regularFile(let hashes, let expectedDigest):
            let parent = target.deletingLastPathComponent()
            try FileManager.default.createDirectory(at: parent, withIntermediateDirectories: true)
            let staged = parent.appendingPathComponent(".\(target.lastPathComponent).mat-\(UUID().uuidString)")
            var promoted = false
            defer {
                if !promoted {
                    try? FileManager.default.removeItem(at: staged)
                }
            }
            guard FileManager.default.createFile(atPath: staged.path, contents: nil) else {
                throw NSError(domain: NSPOSIXErrorDomain, code: Int(EIO))
            }
            var wholeHasher = SHA256()
            do {
                let handle = try FileHandle(forWritingTo: staged)
                defer { try? handle.close() }
                for hash in hashes {
                    let bytes = try readBlock(hash)
                    wholeHasher.update(data: bytes)
                    try handle.write(contentsOf: bytes)
                }
                if durable {
                    let fd = handle.fileDescriptor
                    guard fcntl(fd, F_FULLFSYNC) == 0 || fsync(fd) == 0 else {
                        throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
                    }
                }
            }
            if let expectedDigest {
                let actualDigest = ChunkHash(wholeHasher.finalize().map { String(format: "%02x", $0) }.joined())
                guard actualDigest == expectedDigest else {
                    throw TranscodeError.checksumMismatch(expected: expectedDigest, actual: actualDigest)
                }
            }
            guard rename(staged.path, target.path) == 0 else {
                throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
            }
            if durable { syncFileOrDirectory(parent) }
            promoted = true
        }
    }

    /// Ingest a file from disk directly in a single pass (no full read into
    /// memory). Propagates all read/write errors, verifies the source was not
    /// mutated concurrently (with bounded retries), and computes chunk hashes
    /// and the whole-file digest over the exact same bytes.
    public func ingestFile(_ source: URL) throws -> (hashes: [ChunkHash], digest: ChunkHash) {
        try ingestFile(source, maxRetries: 3, writeChunk: nil, afterChunkRead: nil)
    }

    func ingestFile(
        _ source: URL,
        maxRetries: Int = 3,
        writeChunk: ((Data, URL) throws -> Void)? = nil,
        afterChunkRead: ((Int) throws -> Void)? = nil
    ) throws -> (hashes: [ChunkHash], digest: ChunkHash) {
        let attempts = max(1, maxRetries)
        for attempt in 0..<attempts {
            let fd = Darwin.open(source.path, O_RDONLY | O_CLOEXEC)
            guard fd >= 0 else {
                throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
            }
            defer { Darwin.close(fd) }
            var before = stat()
            guard fstat(fd, &before) == 0 else {
                throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
            }
            let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: false)
            var hashes: [ChunkHash] = []
            var wholeHasher = SHA256()
            var totalRead: Int64 = 0
            var chunkIndex = 0
            while true {
                var nextBlock: Data?
                var readError: Error?
                autoreleasepool {
                    do {
                        nextBlock = try handle.read(upToCount: blockSize)
                    } catch {
                        readError = error
                    }
                }
                if let readError { throw readError }
                guard let block = nextBlock, !block.isEmpty else { break }
                if let afterChunkRead {
                    try afterChunkRead(chunkIndex)
                }
                wholeHasher.update(data: block)
                totalRead += Int64(block.count)
                hashes.append(try persistBlock(block, writeChunk: writeChunk))
                chunkIndex += 1
            }
            var after = stat()
            guard fstat(fd, &after) == 0 else {
                throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
            }
            var pathStat = stat()
            let pathReplaced =
                stat(source.path, &pathStat) != 0
                || pathStat.st_ino != before.st_ino
                || pathStat.st_dev != before.st_dev
            let mutated =
                pathReplaced
                || totalRead != before.st_size
                || after.st_size != before.st_size
                || after.st_mtimespec.tv_sec != before.st_mtimespec.tv_sec
                || after.st_mtimespec.tv_nsec != before.st_mtimespec.tv_nsec
            if mutated {
                if attempt + 1 < attempts { continue }
                throw TranscodeError.concurrentSourceModification(source)
            }
            let digest = ChunkHash(wholeHasher.finalize().map { String(format: "%02x", $0) }.joined())
            return (hashes, digest)
        }
        throw TranscodeError.concurrentSourceModification(source)
    }

    public func chunkPath(_ hash: ChunkHash) -> URL {
        root.appendingPathComponent(hash.value)
    }

    public func exists(_ hash: ChunkHash) -> Bool {
        FileManager.default.fileExists(atPath: chunkPath(hash).path)
    }

    /// Global Has — content-addressed existence check. Updates atime for LRU
    /// and debounces on-disk mtime persistence.
    @discardableResult
    public func has(_ hash: ChunkHash) -> Bool {
        let exists = FileManager.default.fileExists(atPath: chunkPath(hash).path)
        if exists {
            let now = Date()
            var shouldPersist = false
            lock.lock()
            atimes[hash.value] = now
            if let lastDisk = diskAtimes[hash.value] {
                if now.timeIntervalSince(lastDisk) >= Self.diskAtimePersistInterval {
                    diskAtimes[hash.value] = now
                    shouldPersist = true
                }
            } else {
                diskAtimes[hash.value] = now
                shouldPersist = true
            }
            // Ensure size tracked if missing (e.g., after external file creation)
            if sizes[hash.value] == nil {
                let path = chunkPath(hash)
                if let attrs = try? FileManager.default.attributesOfItem(atPath: path.path),
                    let size = attrs[.size] as? UInt64 ?? (attrs[.size] as? Int).map({ UInt64($0) })
                {
                    sizes[hash.value] = size
                    _indexedSize += size
                }
            }
            lock.unlock()
            if shouldPersist {
                try? FileManager.default.setAttributes([.modificationDate: now], ofItemAtPath: chunkPath(hash).path)
            }
        }
        return exists
    }

    /// Has alias for case-insensitive callers (spec calls it `Has`).
    public func Has(_ hash: ChunkHash) -> Bool { has(hash) }

    public func atime(for hash: ChunkHash) -> Date? {
        lock.lock()
        defer { lock.unlock() }
        return atimes[hash.value]
    }

    public func setAtime(_ hash: ChunkHash, _ date: Date) {
        lock.lock()
        atimes[hash.value] = date
        diskAtimes[hash.value] = date
        lock.unlock()
        try? FileManager.default.setAttributes([.modificationDate: date], ofItemAtPath: chunkPath(hash).path)
    }

    public func touch(_ hash: ChunkHash) {
        let now = Date()
        lock.lock()
        atimes[hash.value] = now
        diskAtimes[hash.value] = now
        lock.unlock()
        try? FileManager.default.setAttributes([.modificationDate: now], ofItemAtPath: chunkPath(hash).path)
    }

    public struct ChunkMetadata: Sendable {
        public let hash: ChunkHash
        public let atime: Date
        public let size: UInt64
        public let refCount: Int
    }

    /// Atomic snapshot of all chunk metadata in a single lock acquisition for
    /// O(N log N) single-pass GC eviction.
    public func snapshotMetadata() -> [ChunkMetadata] {
        lock.lock()
        defer { lock.unlock() }
        var out: [ChunkMetadata] = []
        out.reserveCapacity(sizes.count)
        for (key, size) in sizes {
            out.append(
                ChunkMetadata(
                    hash: ChunkHash(unchecked: key),
                    atime: atimes[key] ?? Date.distantPast,
                    size: size,
                    refCount: refCounts[key] ?? 0))
        }
        return out
    }

    public func chunkSize(_ hash: ChunkHash) -> UInt64? {
        lock.lock()
        defer { lock.unlock() }
        return sizes[hash.value]
    }

    public func allChunkHashes() -> [ChunkHash] {
        lock.lock()
        let keys = Array(sizes.keys)
        lock.unlock()
        return keys.map { ChunkHash(unchecked: $0) }
    }

    public func refCount(for hash: ChunkHash) -> Int {
        lock.lock()
        defer { lock.unlock() }
        return refCounts[hash.value] ?? 0
    }

    public func incrementRefCount(_ hash: ChunkHash) {
        lock.lock()
        refCounts[hash.value, default: 0] += 1
        lock.unlock()
    }

    public func decrementRefCount(_ hash: ChunkHash) {
        lock.lock()
        let c = (refCounts[hash.value] ?? 0) - 1
        if c <= 0 {
            refCounts.removeValue(forKey: hash.value)
        } else {
            refCounts[hash.value] = c
        }
        lock.unlock()
    }

    /// Remove a chunk if it exists (used by GC). No-op if already gone.
    public func remove(_ hash: ChunkHash) throws {
        let path = chunkPath(hash)
        let existed = FileManager.default.fileExists(atPath: path.path)
        var removedSize: UInt64 = 0
        lock.lock()
        if let s = sizes[hash.value] { removedSize = s }
        lock.unlock()
        if existed {
            try FileManager.default.removeItem(at: path)
        }
        if existed || removedSize > 0 {
            lock.lock()
            if let s = sizes.removeValue(forKey: hash.value) {
                _indexedSize = _indexedSize >= s ? _indexedSize - s : 0
            } else if removedSize > 0 {
                _indexedSize = _indexedSize >= removedSize ? _indexedSize - removedSize : 0
            }
            atimes.removeValue(forKey: hash.value)
            diskAtimes.removeValue(forKey: hash.value)
            contentSizes.removeValue(forKey: hash.value)
            // Do not clear refCount here; caller manages pinning.
            lock.unlock()
        }
    }

    /// Best-effort free-space report in bytes (sparse, not exact).
    public func diskBytes() -> UInt64 {
        let resourceValues = try? FileManager.default.attributesOfItem(atPath: root.path)
        if let attrs = resourceValues, let size = attrs[.systemSize] as? UInt64 {
            return size
        }
        return 0
    }
}

extension Array where Element == ChunkHash {
    /// SHA256 of the concatenated hashes (a Merkle root) so we can detect
    /// corruption or version drift across the chunk list.
    public var combined: ChunkHash {
        var concat = Data()
        for hash in self { concat.append(hash.rawBytes) }
        return (try? ChunkHash.compute(concat)) ?? ChunkHash(unchecked: "")
    }
}
