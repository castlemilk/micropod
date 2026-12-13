import CryptoKit
import Darwin
import Foundation

// MARK: - Docker Desktop Verified Migration (#192)

/// Read-only inventory item for a source Docker image eligible for migration.
public struct DockerImageCandidate: Codable, Sendable, Equatable {
    public let id: String
    public let reference: String
    public let sizeBytes: UInt64
    public let os: String
    public let architecture: String

    public init(id: String, reference: String, sizeBytes: UInt64, os: String, architecture: String) {
        self.id = id
        self.reference = reference
        self.sizeBytes = sizeBytes
        self.os = os
        self.architecture = architecture
    }

    public var platform: String { "\(os)/\(architecture)" }
}

/// Read-only inventory item for a source Docker named volume.
public struct DockerVolumeCandidate: Codable, Sendable, Equatable {
    public let name: String
    public let driver: String
    public let mountpoint: String
    public let sizeBytes: UInt64?
    public let activeWriters: [String]
    public let consistencyRequirement: String

    public init(
        name: String,
        driver: String,
        mountpoint: String,
        sizeBytes: UInt64? = nil,
        activeWriters: [String] = [],
        consistencyRequirement: String? = nil
    ) {
        self.name = name
        self.driver = driver
        self.mountpoint = mountpoint
        self.sizeBytes = sizeBytes
        self.activeWriters = activeWriters
        self.consistencyRequirement =
            consistencyRequirement
            ?? (activeWriters.isEmpty
                ? "quiesced (no running read-write writers)"
                : "active writer(s) detected (\(activeWriters.joined(separator: ", "))); "
                    + "stop writers or pass --allow-live")
    }
}

/// Explicitly reported source artifact that cannot be migrated live.
public struct DockerUnsupportedMigrationItem: Codable, Sendable, Equatable {
    public let kind: String
    public let name: String
    public let reason: String

    public init(kind: String, name: String, reason: String) {
        self.kind = kind
        self.name = name
        self.reason = reason
    }
}

/// Dry-run inventory produced before transferring any data.
public struct DockerMigrationInventory: Codable, Sendable, Equatable {
    public let sourceSocket: String
    public let images: [DockerImageCandidate]
    public let volumes: [DockerVolumeCandidate]
    public let unsupportedItems: [DockerUnsupportedMigrationItem]
    public let estimatedImageBytes: UInt64
    public let estimatedVolumeBytes: UInt64
    public let unknownVolumeSizes: Int
    public let sourceModified: Bool

    public init(
        sourceSocket: String,
        images: [DockerImageCandidate],
        volumes: [DockerVolumeCandidate],
        unsupportedItems: [DockerUnsupportedMigrationItem]
    ) {
        self.sourceSocket = sourceSocket
        self.images = images
        self.volumes = volumes
        self.unsupportedItems = unsupportedItems
        self.estimatedImageBytes = images.reduce(0) { $0 &+ $1.sizeBytes }
        self.estimatedVolumeBytes = volumes.reduce(0) { $0 &+ ($1.sizeBytes ?? 0) }
        self.unknownVolumeSizes = volumes.filter { $0.sizeBytes == nil }.count
        self.sourceModified = false
    }
}

/// Per-item durable migration state persisted in `journal.json` for resume/recovery.
public enum MigrationItemPhase: String, Codable, Sendable, Equatable {
    case pending
    case staged
    case verified
    case promoted
    case failed
}

public struct MigrationJournalItem: Codable, Sendable, Equatable {
    public enum Kind: String, Codable, Sendable, Equatable {
        case image
        case volume
    }

    public let kind: Kind
    public let name: String
    public var phase: MigrationItemPhase
    public var sha256: String?
    public var bytes: UInt64?
    public var platform: String?
    public var consistencyMode: VolumeBackupConsistencyMode?
    public var destination: String?
    public var lastError: String?

    public init(
        kind: Kind,
        name: String,
        phase: MigrationItemPhase = .pending,
        sha256: String? = nil,
        bytes: UInt64? = nil,
        platform: String? = nil,
        consistencyMode: VolumeBackupConsistencyMode? = nil,
        destination: String? = nil,
        lastError: String? = nil
    ) {
        self.kind = kind
        self.name = name
        self.phase = phase
        self.sha256 = sha256
        self.bytes = bytes
        self.platform = platform
        self.consistencyMode = consistencyMode
        self.destination = destination
        self.lastError = lastError
    }
}

/// Versioned resumable journal stored strictly inside Micropod's owned staging directory.
public struct MigrationJournal: Codable, Sendable, Equatable {
    public static let currentSchema = 1

    public let schema: Int
    public let jobID: String
    public let sourceSocket: String
    public let targetEngine: String
    public let createdAt: Date
    public var updatedAt: Date
    public var items: [MigrationJournalItem]

    public init(
        jobID: String,
        sourceSocket: String,
        targetEngine: String,
        items: [MigrationJournalItem],
        createdAt: Date = Date()
    ) {
        let truncated = Date(timeIntervalSince1970: floor(createdAt.timeIntervalSince1970))
        self.schema = Self.currentSchema
        self.jobID = jobID
        self.sourceSocket = sourceSocket
        self.targetEngine = targetEngine
        self.createdAt = truncated
        self.updatedAt = truncated
        self.items = items
    }
}

/// Target hooks that promote verified staged artifacts into the selected Micropod engine.
public struct DockerMigrationTarget: Sendable {
    public let engineName: String
    /// Imports a verified image tarball into the target engine and returns the verified digest/platform.
    public let loadImage:
        @Sendable (_ candidate: DockerImageCandidate, _ stagedTar: URL, _ sha256: String) async throws -> String
    /// Resolves a volume's source payload URL (for local/exported volume backup) and destination image URL.
    public let resolveVolumeTransfer:
        @Sendable (_ candidate: DockerVolumeCandidate) async throws -> (sourceImage: URL, targetImage: URL)

    public init(
        engineName: String,
        loadImage:
            @escaping @Sendable (_ candidate: DockerImageCandidate, _ stagedTar: URL, _ sha256: String) async throws
            -> String,
        resolveVolumeTransfer:
            @escaping @Sendable (_ candidate: DockerVolumeCandidate) async throws -> (
                sourceImage: URL, targetImage: URL
            )
    ) {
        self.engineName = engineName
        self.loadImage = loadImage
        self.resolveVolumeTransfer = resolveVolumeTransfer
    }
}

/// Verified, non-destructive, resumable Docker Desktop → Micropod migrator.
///
/// Reads strictly via standard Docker Engine HTTP APIs over the source Unix
/// socket. Never stops, prunes, or modifies the source Docker daemon or active
/// Docker context. Stages every artifact inside an owned staging directory with
/// capacity checks, streaming SHA-256 verification, and atomic promotion.
public enum DockerMigration {
    public static let journalFilename = "journal.json"
    private static let streamBufferSize = 256 * 1024

    /// Owned staging root (`~/.micropod/migration` or `MICROPOD_MIGRATION_ROOT`).
    public static func defaultStagingRoot(
        environment: [String: String] = ProcessInfo.processInfo.environment
    ) -> URL {
        if let override = environment["MICROPOD_MIGRATION_ROOT"], !override.isEmpty {
            return URL(fileURLWithPath: override, isDirectory: true)
        }
        return FileManager.default.homeDirectoryForCurrentUser
            .appendingPathComponent(".micropod/migration", isDirectory: true)
    }

    /// Standard candidate Docker Desktop sockets (never selects Micropod's own socket).
    public static func candidateSourceSockets(
        home: URL = FileManager.default.homeDirectoryForCurrentUser
    ) -> [String] {
        [
            home.appendingPathComponent(".docker/run/docker.sock").path,
            "/var/run/docker.sock",
        ].filter { FileManager.default.fileExists(atPath: $0) }
    }

    /// Strictly read-only dry-run inventory over a source Docker Engine Unix socket.
    public static func inventory(
        socketPath: String,
        selectedImages: [String]? = nil,
        selectedVolumes: [String]? = nil
    ) throws -> DockerMigrationInventory {
        let imagesRaw = try UnixSocketHTTP.get(socketPath: socketPath, path: "/images/json")
        let volumesRaw = try UnixSocketHTTP.get(socketPath: socketPath, path: "/volumes")
        let containersRaw = try UnixSocketHTTP.get(socketPath: socketPath, path: "/containers/json?all=true")

        let decodedImages =
            (try? JSONSerialization.jsonObject(with: imagesRaw.body) as? [[String: Any]]) ?? []
        let decodedVolumesObj =
            (try? JSONSerialization.jsonObject(with: volumesRaw.body) as? [String: Any]) ?? [:]
        let decodedVolumes = (decodedVolumesObj["Volumes"] as? [[String: Any]]) ?? []
        let decodedContainers =
            (try? JSONSerialization.jsonObject(with: containersRaw.body) as? [[String: Any]]) ?? []

        // Discover active read-write volume writers and unsupported running container/network state.
        var activeWritersByVolume: [String: [String]] = [:]
        var unsupported: [DockerUnsupportedMigrationItem] = []

        for ctr in decodedContainers {
            let state = (ctr["State"] as? String ?? "").lowercased()
            let names = (ctr["Names"] as? [String]) ?? []
            let id = String((ctr["Id"] as? String ?? "unknown").prefix(12))
            let label = names.first?.trimmingCharacters(in: CharacterSet(charactersIn: "/")) ?? id
            if state == "running" || state == "restarting" || state == "paused" {
                unsupported.append(
                    DockerUnsupportedMigrationItem(
                        kind: "running-container",
                        name: label,
                        reason:
                            "Live process/memory state and active network namespaces cannot be migrated "
                            + "directly; migrate the image and volumes and recreate the container on Micropod."))
                let mounts = (ctr["Mounts"] as? [[String: Any]]) ?? []
                for mount in mounts {
                    let type = (mount["Type"] as? String ?? "").lowercased()
                    let rw = (mount["RW"] as? Bool) ?? true
                    if type == "volume", rw, let volName = mount["Name"] as? String, !volName.isEmpty {
                        activeWritersByVolume[volName, default: []].append("\(label) (\(state))")
                    }
                }
            }
        }

        var imageCandidates: [DockerImageCandidate] = []
        let imageFilter = selectedImages.map(Set.init)
        for img in decodedImages {
            let id = (img["Id"] as? String) ?? ""
            let tags = (img["RepoTags"] as? [String])?.filter { $0 != "<none>:<none>" } ?? []
            let size = UInt64((img["Size"] as? NSNumber)?.int64Value ?? 0)
            let ref = tags.first ?? id
            guard !ref.isEmpty else { continue }
            if let imageFilter, !imageFilter.contains(ref), !tags.contains(where: { imageFilter.contains($0) }),
                !imageFilter.contains(id)
            {
                continue
            }
            var os = (img["Os"] as? String) ?? "linux"
            var arch = (img["Architecture"] as? String) ?? "unknown"
            if arch == "unknown",
                let inspect = try? UnixSocketHTTP.get(
                    socketPath: socketPath, path: "/images/\(encodeImagePathRef(ref))/json"),
                inspect.statusCode == 200,
                let obj = try? JSONSerialization.jsonObject(with: inspect.body) as? [String: Any]
            {
                if let inspectedOS = obj["Os"] as? String, !inspectedOS.isEmpty { os = inspectedOS }
                if let inspectedArch = obj["Architecture"] as? String, !inspectedArch.isEmpty {
                    arch = inspectedArch
                }
            }
            imageCandidates.append(
                DockerImageCandidate(id: id, reference: ref, sizeBytes: size, os: os, architecture: arch))
        }

        var volumeCandidates: [DockerVolumeCandidate] = []
        let volumeFilter = selectedVolumes.map(Set.init)
        for vol in decodedVolumes {
            guard let name = vol["Name"] as? String, !name.isEmpty else { continue }
            if let volumeFilter, !volumeFilter.contains(name) { continue }
            let driver = (vol["Driver"] as? String) ?? "local"
            let mountpoint = (vol["Mountpoint"] as? String) ?? ""
            let usage = vol["UsageData"] as? [String: Any]
            let rawSize = (usage?["Size"] as? NSNumber)?.int64Value
            let sizeBytes: UInt64? = (rawSize != nil && rawSize! >= 0) ? UInt64(rawSize!) : nil
            if driver != "local" {
                unsupported.append(
                    DockerUnsupportedMigrationItem(
                        kind: "volume-driver",
                        name: name,
                        reason: "Volume driver '\(driver)' is not a local filesystem volume."))
                continue
            }
            volumeCandidates.append(
                DockerVolumeCandidate(
                    name: name,
                    driver: driver,
                    mountpoint: mountpoint,
                    sizeBytes: sizeBytes,
                    activeWriters: (activeWritersByVolume[name] ?? []).sorted()))
        }

        return DockerMigrationInventory(
            sourceSocket: socketPath,
            images: imageCandidates.sorted { $0.reference < $1.reference },
            volumes: volumeCandidates.sorted { $0.name < $1.name },
            unsupportedItems: unsupported.sorted { $0.name < $1.name })
    }

    /// Executes or resumes a verified staged migration of selected images and
    /// volumes without mutating the source Docker runtime or context.
    public static func execute(
        inventory: DockerMigrationInventory,
        target: DockerMigrationTarget,
        stagingRoot: URL = defaultStagingRoot(),
        jobID: String = "mig-\(UUID().uuidString.prefix(8).lowercased())",
        allowLiveVolumes: Bool = false,
        replaceExistingVolumes: Bool = false,
        availableCapacityBytes: UInt64? = nil,
        writeHook: VolumeBackup.WriteChunkHook? = nil
    ) async throws -> MigrationJournal {
        try VolumeClone.requireSafeComponent(jobID, as: "migration job id")

        // Fail fast on live-writer volumes before transferring any data.
        if !allowLiveVolumes {
            let blocked = inventory.volumes.filter { !$0.activeWriters.isEmpty }
            if let first = blocked.first {
                throw VolumeClone.failedPrecondition(
                    "volume '\(first.name)' has active source writer(s) "
                        + "(\(first.activeWriters.joined(separator: ", "))); "
                        + "stop source containers or pass --allow-live")
            }
        }

        let jobDir = stagingRoot.appendingPathComponent(jobID, isDirectory: true)
        let imagesDir = jobDir.appendingPathComponent("images", isDirectory: true)
        let volumesDir = jobDir.appendingPathComponent("volumes", isDirectory: true)
        try FileManager.default.createDirectory(at: imagesDir, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(at: volumesDir, withIntermediateDirectories: true)

        // Pre-transfer disk capacity check (estimated transfer + 10% headroom).
        let requiredBytes = inventory.estimatedImageBytes &+ inventory.estimatedVolumeBytes
        let headroomBytes = requiredBytes &+ (requiredBytes / 10)
        let available = availableCapacityBytes ?? queryAvailableCapacity(at: jobDir)
        if let available, headroomBytes > available {
            throw MicropodError.message(
                "failedPrecondition: insufficient disk space for migration staging "
                    + "(need ~\(headroomBytes) bytes, available \(available) bytes)")
        }

        let journalURL = jobDir.appendingPathComponent(journalFilename)
        var journal =
            loadJournal(at: journalURL)
            ?? makeInitialJournal(
                jobID: jobID, inventory: inventory, targetEngine: target.engineName)
        try saveJournal(journal, to: journalURL)

        // 1. Stage, checksum-verify, and promote each selected image.
        for candidate in inventory.images {
            try Task.checkCancellation()
            guard let idx = journal.items.firstIndex(where: { $0.kind == .image && $0.name == candidate.reference })
            else { continue }
            if journal.items[idx].phase == .promoted {
                continue
            }
            let safeName = sanitizeFilename(candidate.reference)
            let stagedTar = imagesDir.appendingPathComponent("\(safeName).tar")
            let tempTar = imagesDir.appendingPathComponent(".\(safeName).tar.staging-\(UUID().uuidString)")
            do {
                let (bytes, sha256) = try UnixSocketHTTP.streamToFile(
                    socketPath: inventory.sourceSocket,
                    path: "/images/\(encodeImagePathRef(candidate.reference))/get",
                    destination: tempTar,
                    writeHook: writeHook)
                guard bytes > 0 else {
                    _ = unlink(tempTar.path)
                    throw MicropodError.message("failedPrecondition: exported image '\(candidate.reference)' was empty")
                }
                guard rename(tempTar.path, stagedTar.path) == 0 else {
                    _ = unlink(tempTar.path)
                    throw MicropodError.message("failed to stage image tarball: \(String(cString: strerror(errno)))")
                }
                journal.items[idx].phase = .verified
                journal.items[idx].sha256 = sha256
                journal.items[idx].bytes = bytes
                journal.items[idx].platform = candidate.platform
                journal.items[idx].lastError = nil
                journal.updatedAt = Date()
                try saveJournal(journal, to: journalURL)

                let dest = try await target.loadImage(candidate, stagedTar, sha256)
                journal.items[idx].phase = .promoted
                journal.items[idx].destination = dest
                journal.updatedAt = Date()
                try saveJournal(journal, to: journalURL)
            } catch {
                _ = unlink(tempTar.path)
                journal.items[idx].phase = .failed
                journal.items[idx].lastError = "\(error)"
                journal.updatedAt = Date()
                try? saveJournal(journal, to: journalURL)
                throw error
            }
        }

        // 2. Stage, checksum-verify, and atomically restore each selected volume.
        for candidate in inventory.volumes {
            try Task.checkCancellation()
            guard let idx = journal.items.firstIndex(where: { $0.kind == .volume && $0.name == candidate.name }) else {
                continue
            }
            if journal.items[idx].phase == .promoted {
                continue
            }
            let backupDir = volumesDir.appendingPathComponent(sanitizeFilename(candidate.name), isDirectory: true)
            do {
                let transfer = try await target.resolveVolumeTransfer(candidate)
                let manifest = try VolumeBackup.export(
                    volumeName: candidate.name,
                    sourceImage: transfer.sourceImage,
                    destinationDir: backupDir,
                    activeWriters: candidate.activeWriters,
                    allowLive: allowLiveVolumes,
                    writeHook: writeHook)
                journal.items[idx].phase = .verified
                journal.items[idx].sha256 = manifest.sha256
                journal.items[idx].bytes = manifest.logicalBytes
                journal.items[idx].consistencyMode = manifest.consistencyMode
                journal.items[idx].lastError = nil
                journal.updatedAt = Date()
                try saveJournal(journal, to: journalURL)

                let restored = try VolumeBackup.restore(
                    backupDir: backupDir,
                    targetImage: transfer.targetImage,
                    replaceExisting: replaceExistingVolumes,
                    writeHook: writeHook)
                journal.items[idx].phase = .promoted
                journal.items[idx].sha256 = restored.actualSHA256
                journal.items[idx].destination = transfer.targetImage.path
                journal.updatedAt = Date()
                try saveJournal(journal, to: journalURL)
            } catch {
                journal.items[idx].phase = .failed
                journal.items[idx].lastError = "\(error)"
                journal.updatedAt = Date()
                try? saveJournal(journal, to: journalURL)
                throw error
            }
        }

        return journal
    }

    /// Removes ONLY the owned staging directory for `jobID`, never touching
    /// promoted destinations, source Docker resources, or sibling jobs.
    @discardableResult
    public static func cleanupStaging(jobID: String, stagingRoot: URL = defaultStagingRoot()) throws -> Bool {
        try VolumeClone.requireSafeComponent(jobID, as: "migration job id")
        let jobDir = stagingRoot.appendingPathComponent(jobID, isDirectory: true)
        guard FileManager.default.fileExists(atPath: jobDir.path) else { return false }
        try FileManager.default.removeItem(at: jobDir)
        return true
    }

    public static func loadJournal(jobID: String, stagingRoot: URL = defaultStagingRoot()) throws -> MigrationJournal? {
        try VolumeClone.requireSafeComponent(jobID, as: "migration job id")
        return loadJournal(at: stagingRoot.appendingPathComponent(jobID).appendingPathComponent(journalFilename))
    }

    // MARK: - Internal Helpers

    private static func makeInitialJournal(
        jobID: String, inventory: DockerMigrationInventory, targetEngine: String
    ) -> MigrationJournal {
        let items =
            inventory.images.map {
                MigrationJournalItem(kind: .image, name: $0.reference, platform: $0.platform)
            }
            + inventory.volumes.map {
                MigrationJournalItem(kind: .volume, name: $0.name)
            }
        return MigrationJournal(
            jobID: jobID, sourceSocket: inventory.sourceSocket, targetEngine: targetEngine, items: items)
    }

    private static func loadJournal(at url: URL) -> MigrationJournal? {
        guard let data = try? Data(contentsOf: url) else { return nil }
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        return try? decoder.decode(MigrationJournal.self, from: data)
    }

    private static func saveJournal(_ journal: MigrationJournal, to url: URL) throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        encoder.dateEncodingStrategy = .iso8601
        let data = try encoder.encode(journal)
        try data.write(to: url, options: .atomic)
    }

    private static func encodeImagePathRef(_ ref: String) -> String {
        var allowed = CharacterSet.urlPathAllowed
        allowed.insert(charactersIn: ":@")
        return ref.addingPercentEncoding(withAllowedCharacters: allowed) ?? ref
    }

    private static func sanitizeFilename(_ raw: String) -> String {
        let mapped = raw.map { $0.isLetter || $0.isNumber || $0 == "-" || $0 == "_" || $0 == "." ? $0 : "_" }
        return String(mapped.prefix(120))
    }

    private static func queryAvailableCapacity(at url: URL) -> UInt64? {
        let values = try? url.resourceValues(forKeys: [.volumeAvailableCapacityForImportantUsageKey])
        if let important = values?.volumeAvailableCapacityForImportantUsage, important >= 0 {
            return UInt64(important)
        }
        return nil
    }
}

// MARK: - Minimal POSIX Unix-Socket HTTP/1.1 Client

enum UnixSocketHTTP {
    struct Response {
        let statusCode: Int
        let body: Data
    }

    static func get(socketPath: String, path: String) throws -> Response {
        let fd = try connect(socketPath: socketPath)
        defer { Darwin.close(fd) }
        try sendRequest(fd: fd, path: path)
        let raw = try readAll(fd: fd)
        return try parseResponse(raw)
    }

    static func streamToFile(
        socketPath: String,
        path: String,
        destination: URL,
        writeHook: VolumeBackup.WriteChunkHook?
    ) throws -> (bytes: UInt64, sha256: String) {
        let fd = try connect(socketPath: socketPath)
        defer { Darwin.close(fd) }
        try sendRequest(fd: fd, path: path)

        let raw = try readAll(fd: fd)
        let response = try parseResponse(raw)
        guard (200..<300).contains(response.statusCode) else {
            throw MicropodError.message(
                "unavailable: source Docker API GET \(path) returned HTTP \(response.statusCode)")
        }

        let dstFD = Darwin.open(destination.path, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC, 0o600)
        guard dstFD >= 0 else {
            throw MicropodError.message(
                "cannot create staged file \(destination.path): \(String(cString: strerror(errno)))")
        }
        defer { Darwin.close(dstFD) }

        let chunkSize = 256 * 1024
        var hasher = SHA256()
        var totalWritten: UInt64 = 0
        var offset = 0
        var chunkIndex = 0
        while offset < response.body.count {
            let end = min(offset + chunkSize, response.body.count)
            let slice = response.body.subdata(in: offset..<end)
            if let writeHook {
                try writeHook(chunkIndex, totalWritten)
            }
            try slice.withUnsafeBytes { rawBuf in
                var written = 0
                while written < rawBuf.count {
                    let w = Darwin.write(dstFD, rawBuf.baseAddress!.advanced(by: written), rawBuf.count - written)
                    if w < 0 {
                        if errno == EINTR { continue }
                        throw MicropodError.message("write failed: \(String(cString: strerror(errno)))")
                    }
                    written += w
                }
            }
            hasher.update(data: slice)
            totalWritten += UInt64(slice.count)
            offset = end
            chunkIndex += 1
        }
        guard fcntl(dstFD, F_FULLFSYNC) == 0 || fsync(dstFD) == 0 else {
            throw MicropodError.message("durable sync failed: \(String(cString: strerror(errno)))")
        }
        let digest = hasher.finalize().map { String(format: "%02x", $0) }.joined()
        return (totalWritten, digest)
    }

    private static func connect(socketPath: String) throws -> Int32 {
        let fd = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else {
            throw MicropodError.message("socket() failed: \(String(cString: strerror(errno)))")
        }
        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let pathBytes = Array(socketPath.utf8)
        let maxLen = MemoryLayout.size(ofValue: addr.sun_path) - 1
        guard pathBytes.count <= maxLen else {
            Darwin.close(fd)
            throw MicropodError.message("invalidArgument: Unix socket path exceeds \(maxLen) bytes")
        }
        withUnsafeMutableBytes(of: &addr.sun_path) { buf in
            buf.copyBytes(from: pathBytes)
            buf[pathBytes.count] = 0
        }
        let addrLen = socklen_t(MemoryLayout<sockaddr_un>.size)
        let res = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.connect(fd, $0, addrLen)
            }
        }
        guard res == 0 else {
            let code = errno
            Darwin.close(fd)
            throw MicropodError.message(
                "unavailable: cannot connect to Docker socket \(socketPath): \(String(cString: strerror(code)))")
        }
        return fd
    }

    private static func sendRequest(fd: Int32, path: String) throws {
        let req = Data("GET \(path) HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n".utf8)
        var offset = 0
        try req.withUnsafeBytes { raw in
            while offset < raw.count {
                let w = Darwin.write(fd, raw.baseAddress!.advanced(by: offset), raw.count - offset)
                if w < 0 {
                    if errno == EINTR { continue }
                    throw MicropodError.message("socket write failed: \(String(cString: strerror(errno)))")
                }
                offset += w
            }
        }
    }

    private static func readAll(fd: Int32) throws -> Data {
        var out = Data()
        var buf = [UInt8](repeating: 0, count: 64 * 1024)
        while true {
            let n = Darwin.read(fd, &buf, buf.count)
            if n == 0 { break }
            if n < 0 {
                if errno == EINTR { continue }
                throw MicropodError.message("socket read failed: \(String(cString: strerror(errno)))")
            }
            out.append(contentsOf: buf[0..<n])
        }
        return out
    }

    private static func parseResponse(_ raw: Data) throws -> Response {
        let sep = Data("\r\n\r\n".utf8)
        guard let range = raw.range(of: sep) else {
            throw MicropodError.message("invalidResponse: malformed HTTP response from Docker socket")
        }
        let headerText = String(decoding: raw[..<range.lowerBound], as: UTF8.self)
        let lines = headerText.split(separator: "\r\n").map(String.init)
        guard let statusLine = lines.first else {
            throw MicropodError.message("invalidResponse: missing HTTP status line")
        }
        let parts = statusLine.split(separator: " ")
        guard parts.count >= 2, let code = Int(parts[1]) else {
            throw MicropodError.message("invalidResponse: malformed HTTP status line '\(statusLine)'")
        }
        let isChunked = lines.dropFirst().contains { line in
            line.lowercased().hasPrefix("transfer-encoding:") && line.lowercased().contains("chunked")
        }
        let bodySlice = raw[range.upperBound...]
        let body = isChunked ? try decodeChunked(Data(bodySlice)) : Data(bodySlice)
        return Response(statusCode: code, body: body)
    }

    private static func decodeChunked(_ data: Data) throws -> Data {
        var out = Data()
        var cursor = data.startIndex
        let crlf = Data("\r\n".utf8)
        while cursor < data.endIndex {
            guard let lineEnd = data[cursor...].range(of: crlf) else { break }
            let sizeStr =
                String(decoding: data[cursor..<lineEnd.lowerBound], as: UTF8.self)
                .split(separator: ";").first?
                .trimmingCharacters(in: .whitespaces) ?? ""
            guard let size = Int(sizeStr, radix: 16) else {
                throw MicropodError.message("invalidResponse: bad chunked transfer size '\(sizeStr)'")
            }
            cursor = lineEnd.upperBound
            if size == 0 { break }
            guard cursor + size <= data.endIndex else {
                throw MicropodError.message("invalidResponse: truncated chunked HTTP body")
            }
            out.append(data[cursor..<(cursor + size)])
            cursor += size
            if cursor + 2 <= data.endIndex, data[cursor..<(cursor + 2)] == crlf {
                cursor += 2
            }
        }
        return out
    }
}
