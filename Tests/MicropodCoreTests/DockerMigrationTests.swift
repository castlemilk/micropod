import CryptoKit
import Darwin
import Foundation
import XCTest

@testable import MicropodCore

/// Minimal POSIX AF_UNIX HTTP/1.1 mock Docker server for migration tests.
private final class MockDockerUnixServer: @unchecked Sendable {
    let socketPath: String
    private let listenFD: Int32
    private var thread: Thread?
    private let lock = NSLock()
    private var stopped = false
    private(set) var requestsSeen: [String] = []
    private let routes: [String: (status: Int, body: Data, chunked: Bool)]

    init(socketPath: String, routes: [String: (status: Int, body: Data, chunked: Bool)]) throws {
        self.socketPath = socketPath
        self.routes = routes
        _ = unlink(socketPath)
        let fd = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let bytes = Array(socketPath.utf8)
        withUnsafeMutableBytes(of: &addr.sun_path) { buf in
            buf.copyBytes(from: bytes)
            buf[bytes.count] = 0
        }
        let addrLen = socklen_t(MemoryLayout<sockaddr_un>.size)
        let bound = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                Darwin.bind(fd, $0, addrLen)
            }
        }
        guard bound == 0, Darwin.listen(fd, 16) == 0 else {
            let code = errno
            Darwin.close(fd)
            throw POSIXError(.init(rawValue: code) ?? .EIO)
        }
        self.listenFD = fd
        let t = Thread { [weak self] in self?.serveLoop() }
        t.start()
        self.thread = t
    }

    func stop() {
        lock.withLock { stopped = true }
        Darwin.shutdown(listenFD, SHUT_RDWR)
        Darwin.close(listenFD)
        _ = unlink(socketPath)
    }

    private func serveLoop() {
        while true {
            let clientFD = Darwin.accept(listenFD, nil, nil)
            if clientFD < 0 {
                if lock.withLock({ stopped }) { break }
                continue
            }
            handle(clientFD)
            Darwin.close(clientFD)
        }
    }

    private func handle(_ fd: Int32) {
        var buf = [UInt8](repeating: 0, count: 4096)
        let n = Darwin.read(fd, &buf, buf.count)
        guard n > 0 else { return }
        let reqText = String(decoding: buf[0..<n], as: UTF8.self)
        let firstLine = reqText.split(separator: "\r\n").first.map(String.init) ?? ""
        let parts = firstLine.split(separator: " ")
        let path = parts.count >= 2 ? String(parts[1]) : "/"
        lock.withLock { requestsSeen.append(firstLine) }

        let response = routes[path] ?? (404, Data("not found".utf8), false)
        var payload = Data()
        if response.chunked {
            let header =
                "HTTP/1.1 \(response.status) OK\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n"
            payload.append(Data(header.utf8))
            let hex = String(response.body.count, radix: 16)
            payload.append(Data("\(hex)\r\n".utf8))
            payload.append(response.body)
            payload.append(Data("\r\n0\r\n\r\n".utf8))
        } else {
            let header =
                "HTTP/1.1 \(response.status) OK\r\nContent-Length: \(response.body.count)\r\nConnection: close\r\n\r\n"
            payload.append(Data(header.utf8))
            payload.append(response.body)
        }
        payload.withUnsafeBytes { raw in
            var sent = 0
            while sent < raw.count {
                let w = Darwin.write(fd, raw.baseAddress!.advanced(by: sent), raw.count - sent)
                if w <= 0 { break }
                sent += w
            }
        }
    }
}

final class DockerMigrationTests: XCTestCase {
    private var root: URL!
    private var socketPath: String!

    override func setUpWithError() throws {
        // Short /tmp path keeps AF_UNIX sun_path well under the 104-byte macOS limit.
        let shortID = String(UUID().uuidString.prefix(8))
        root = URL(fileURLWithPath: "/tmp/mp-mig-\(shortID)", isDirectory: true)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        socketPath = root.appendingPathComponent("d.sock").path
    }

    override func tearDownWithError() throws {
        if let root {
            try? FileManager.default.removeItem(at: root)
        }
    }

    private func makeFixtureServer(
        imageTarPayload: Data,
        volumeActiveWriter: Bool = false
    ) throws -> MockDockerUnixServer {
        let imagesJSON = """
            [
              {
                "Id": "sha256:1111111111111111111111111111111111111111111111111111111111111111",
                "RepoTags": ["myapp:v1"],
                "Size": \(imageTarPayload.count)
              }
            ]
            """
        let imageInspectJSON = """
            {"Id":"sha256:11111111","Os":"linux","Architecture":"arm64"}
            """
        let volumesJSON = """
            {
              "Volumes": [
                {"Name": "pgdata", "Driver": "local", "Mountpoint": "/var/lib/docker/volumes/pgdata", "UsageData": {"Size": 65536}},
                {"Name": "nfs-share", "Driver": "nfs", "Mountpoint": "/mnt/nfs"}
              ]
            }
            """
        let containersJSON: String
        if volumeActiveWriter {
            containersJSON = """
                [
                  {
                    "Id": "abcdef123456",
                    "Names": ["/postgres-prod"],
                    "State": "running",
                    "Mounts": [{"Type": "volume", "Name": "pgdata", "RW": true}]
                  }
                ]
                """
        } else {
            containersJSON = """
                [
                  {
                    "Id": "abcdef123456",
                    "Names": ["/postgres-prod"],
                    "State": "exited",
                    "Mounts": [{"Type": "volume", "Name": "pgdata", "RW": true}]
                  }
                ]
                """
        }
        return try MockDockerUnixServer(
            socketPath: socketPath,
            routes: [
                "/images/json": (200, Data(imagesJSON.utf8), false),
                "/images/myapp:v1/json": (200, Data(imageInspectJSON.utf8), false),
                "/images/myapp:v1/get": (200, imageTarPayload, true),
                "/volumes": (200, Data(volumesJSON.utf8), false),
                "/containers/json?all=true": (200, Data(containersJSON.utf8), false),
            ])
    }

    func testDryRunInventoryReportsBytesUnsupportedItemsAndLiveWriterPolicyWithoutModifyingSource() throws {
        let tar = Data(repeating: 0x42, count: 4096)
        let server = try makeFixtureServer(imageTarPayload: tar, volumeActiveWriter: true)
        defer { server.stop() }

        let inv = try DockerMigration.inventory(socketPath: socketPath)
        XCTAssertFalse(inv.sourceModified)
        XCTAssertEqual(inv.images.count, 1)
        XCTAssertEqual(inv.images[0].reference, "myapp:v1")
        XCTAssertEqual(inv.images[0].platform, "linux/arm64")
        XCTAssertEqual(inv.estimatedImageBytes, 4096)

        // Local volume included with active-writer requirement; NFS driver reported unsupported.
        XCTAssertEqual(inv.volumes.count, 1)
        XCTAssertEqual(inv.volumes[0].name, "pgdata")
        XCTAssertEqual(inv.volumes[0].activeWriters, ["postgres-prod (running)"])
        XCTAssertTrue(inv.volumes[0].consistencyRequirement.contains("--allow-live"))
        XCTAssertEqual(inv.estimatedVolumeBytes, 65536)

        XCTAssertTrue(
            inv.unsupportedItems.contains(where: { $0.kind == "running-container" && $0.name == "postgres-prod" }))
        XCTAssertTrue(
            inv.unsupportedItems.contains(where: { $0.kind == "volume-driver" && $0.name == "nfs-share" }))

        // Strictly read-only: only GET requests were sent to the source Docker socket.
        XCTAssertTrue(server.requestsSeen.allSatisfy { $0.hasPrefix("GET ") })
    }

    private func makePatternData(byteCount: Int, multiplier: Int, offset: Int = 0) -> Data {
        var bytes = [UInt8](repeating: 0, count: byteCount)
        for i in 0..<byteCount {
            bytes[i] = UInt8((i * multiplier + offset) & 0xFF)
        }
        return Data(bytes)
    }

    func testVerifiedMigrationPromotesImagesAndVolumesAndPreservesSourceAndPermissions() async throws {
        let tar = makePatternData(byteCount: 300 * 1024, multiplier: 11)
        let expectedTarSHA = SHA256.hash(data: tar).map { String(format: "%02x", $0) }.joined()
        let server = try makeFixtureServer(imageTarPayload: tar, volumeActiveWriter: false)
        defer { server.stop() }

        let sourceVol = root.appendingPathComponent("src-pgdata.img")
        let volBytes = makePatternData(byteCount: 64 * 1024, multiplier: 7, offset: 1)
        try volBytes.write(to: sourceVol)
        XCTAssertEqual(Darwin.chmod(sourceVol.path, 0o640), 0)

        let targetVol = root.appendingPathComponent("dst-pgdata.img")
        let stagingRoot = root.appendingPathComponent("staging", isDirectory: true)

        final class LoadedRecorder: @unchecked Sendable {
            var loaded: [(ref: String, sha: String, platform: String, size: Int)] = []
        }
        let recorder = LoadedRecorder()
        let target = DockerMigrationTarget(
            engineName: "hvf",
            loadImage: { candidate, stagedTar, sha in
                let data = try Data(contentsOf: stagedTar)
                recorder.loaded.append((candidate.reference, sha, candidate.platform, data.count))
                return "hvf:\(candidate.reference)"
            },
            resolveVolumeTransfer: { _ in (sourceVol, targetVol) })

        let inv = try DockerMigration.inventory(socketPath: socketPath)
        let journal = try await DockerMigration.execute(
            inventory: inv,
            target: target,
            stagingRoot: stagingRoot,
            jobID: "job-verify-1")

        XCTAssertEqual(journal.items.count, 2)
        XCTAssertTrue(journal.items.allSatisfy { $0.phase == .promoted })
        XCTAssertEqual(recorder.loaded.count, 1)
        XCTAssertEqual(recorder.loaded[0].sha, expectedTarSHA)
        XCTAssertEqual(recorder.loaded[0].platform, "linux/arm64")
        XCTAssertEqual(recorder.loaded[0].size, tar.count)

        // Volume bytes & POSIX permissions verified after atomic restore; source untouched.
        XCTAssertEqual(try Data(contentsOf: targetVol), volBytes)
        XCTAssertEqual(try Data(contentsOf: sourceVol), volBytes)
        var st = Darwin.stat()
        XCTAssertEqual(lstat(targetVol.path, &st), 0)
        XCTAssertEqual(st.st_mode & 0o777, 0o640)

        // Owned-only staging cleanup leaves promoted destination and source intact.
        XCTAssertTrue(try DockerMigration.cleanupStaging(jobID: "job-verify-1", stagingRoot: stagingRoot))
        XCTAssertFalse(FileManager.default.fileExists(atPath: stagingRoot.appendingPathComponent("job-verify-1").path))
        XCTAssertTrue(FileManager.default.fileExists(atPath: targetVol.path))
        XCTAssertTrue(FileManager.default.fileExists(atPath: sourceVol.path))
    }

    func testOutOfSpaceLiveWriterRefusalAndInterruptedResumePreserveDestinations() async throws {
        let tar = makePatternData(byteCount: 300 * 1024, multiplier: 5)
        let server = try makeFixtureServer(imageTarPayload: tar, volumeActiveWriter: true)
        defer { server.stop() }

        let sourceVol = root.appendingPathComponent("src-live.img")
        let volBytes = makePatternData(byteCount: 320 * 1024, multiplier: 3)
        try volBytes.write(to: sourceVol)

        let existingTarget = root.appendingPathComponent("existing-dst.img")
        let sentinel = Data("untouched-existing-destination".utf8)
        try sentinel.write(to: existingTarget)

        let stagingRoot = root.appendingPathComponent("staging-resume", isDirectory: true)
        let inv = try DockerMigration.inventory(socketPath: socketPath)

        final class Counter: @unchecked Sendable {
            var loadCalls = 0
        }
        let counter = Counter()
        let target = DockerMigrationTarget(
            engineName: "hvf",
            loadImage: { candidate, _, _ in
                counter.loadCalls += 1
                return "hvf:\(candidate.reference)"
            },
            resolveVolumeTransfer: { _ in (sourceVol, existingTarget) })

        // 1. Live-writer volume refused before any transfer when allowLiveVolumes == false.
        do {
            _ = try await DockerMigration.execute(
                inventory: inv, target: target, stagingRoot: stagingRoot, jobID: "job-live-refuse",
                allowLiveVolumes: false)
            XCTFail("Expected active source writer to be refused")
        } catch {
            XCTAssertTrue("\(error)".contains("failedPrecondition"))
        }
        XCTAssertEqual(counter.loadCalls, 0)
        XCTAssertEqual(try Data(contentsOf: existingTarget), sentinel)

        // 2. Insufficient disk capacity refused before any transfer.
        do {
            _ = try await DockerMigration.execute(
                inventory: inv, target: target, stagingRoot: stagingRoot, jobID: "job-enospc",
                allowLiveVolumes: true, availableCapacityBytes: 1024)
            XCTFail("Expected insufficient disk space error")
        } catch {
            XCTAssertTrue("\(error)".contains("insufficient disk space"))
        }
        XCTAssertEqual(counter.loadCalls, 0)

        // 3. Simulated mid-stream interruption during volume restore leaves existing target intact,
        //    persists image as promoted in journal, and resume finishes ONLY the remaining volume!
        final class FailOnce: @unchecked Sendable {
            var hitVolumeRestore = false
        }
        let failState = FailOnce()
        do {
            _ = try await DockerMigration.execute(
                inventory: inv,
                target: target,
                stagingRoot: stagingRoot,
                jobID: "job-resume-1",
                allowLiveVolumes: true,
                replaceExistingVolumes: true,
                writeHook: { chunkIndex, _ in
                    // Image succeeds (counter.loadCalls becomes 1), then volume chunk 1 fails!
                    if counter.loadCalls == 1 && chunkIndex == 1 && !failState.hitVolumeRestore {
                        failState.hitVolumeRestore = true
                        throw MicropodError.message("simulated interruption during volume export")
                    }
                })
            XCTFail("Expected simulated interruption")
        } catch {
            XCTAssertTrue("\(error)".contains("simulated interruption"))
        }

        // Existing target is still byte-for-byte untouched!
        XCTAssertEqual(try Data(contentsOf: existingTarget), sentinel)
        let partialJournal = try XCTUnwrap(
            try DockerMigration.loadJournal(jobID: "job-resume-1", stagingRoot: stagingRoot))
        XCTAssertEqual(partialJournal.items.first(where: { $0.kind == .image })?.phase, .promoted)
        XCTAssertEqual(partialJournal.items.first(where: { $0.kind == .volume })?.phase, .failed)

        // Resume same jobID: skips already-promoted image (loadCalls stays 1) and finishes volume!
        let resumed = try await DockerMigration.execute(
            inventory: inv,
            target: target,
            stagingRoot: stagingRoot,
            jobID: "job-resume-1",
            allowLiveVolumes: true,
            replaceExistingVolumes: true)
        XCTAssertEqual(counter.loadCalls, 1, "Resume must not re-import already promoted images")
        XCTAssertTrue(resumed.items.allSatisfy { $0.phase == .promoted })
        XCTAssertEqual(try Data(contentsOf: existingTarget), volBytes)
    }
}
