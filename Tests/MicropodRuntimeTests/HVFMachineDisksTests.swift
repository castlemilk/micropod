import CryptoKit
import Darwin
import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

/// `micropod machine disk grow` without a VM: sizes read from the image and
/// its ext4 superblock, and every refusal made before anything is cloned.
/// The grow itself (a maintenance boot, kills at each step) is exercised on a
/// throwaway machine.
final class HVFMachineDisksTests: XCTestCase {
    private var root: URL!

    override func setUp() {
        root = URL(fileURLWithPath: "/tmp/mpdisk-t-\(UUID().uuidString.prefix(8))")
        try? FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: root)
    }

    private var layout: HVFMachineLayout { HVFMachineLayout(root: root) }

    /// A sparse image of `bytes` whose superblock says `fsBytes` (4 KiB blocks).
    private func image(_ url: URL, bytes: UInt64, fsBytes: UInt64) throws {
        FileManager.default.createFile(atPath: url.path, contents: nil)
        let handle = try FileHandle(forWritingTo: url)
        defer { try? handle.close() }
        var sb = [UInt8](repeating: 0, count: 1024)
        func put32(_ value: UInt64, at offset: Int) {
            for i in 0..<4 { sb[offset + i] = UInt8((value >> (8 * UInt64(i))) & 0xff) }
        }
        sb[0x38] = 0x53
        sb[0x39] = 0xEF
        put32(fsBytes / 4096, at: 0x04)
        put32(2, at: 0x18)
        try handle.seek(toOffset: 1024)
        handle.write(Data(sb))
        try handle.truncate(atOffset: bytes)
    }

    func testSizesReadTheImageAndItsFilesystem() throws {
        try image(layout.disk, bytes: 64 << 30, fsBytes: 32 << 30)
        let sizes = try XCTUnwrap(HVFMachineDisks.sizes(.os, layout: layout))
        XCTAssertEqual(sizes.imageBytes, 64 << 30)
        XCTAssertEqual(sizes.filesystemBytes, 32 << 30)
        XCTAssertTrue(sizes.filesystemBehind, "an image larger than its filesystem is a grow that did not finish")
        XCTAssertLessThan(sizes.allocatedBytes ?? .max, 1 << 20, "the image is sparse")
        XCTAssertNil(HVFMachineDisks.sizes(.cache, layout: layout), "no cache disk")
        let notExt4 = root.appendingPathComponent("plain")
        FileManager.default.createFile(atPath: notExt4.path, contents: Data(count: 4096))
        XCTAssertNil(HVFMachineDisks.ext4Bytes(notExt4))
    }

    func testGrowRefusesBeforeAnythingIsCloned() async throws {
        try image(layout.disk, bytes: 32 << 30, fsBytes: 32 << 30)
        try FileManager.default.createDirectory(at: layout.tools, withIntermediateDirectories: true)
        let leftover = root.appendingPathComponent(".grow-0000-disk.ext4")
        FileManager.default.createFile(atPath: leftover.path, contents: nil)
        func refusal(_ targets: [HVFMachineDisks.Disk: UInt64]) async -> String {
            do {
                try await HVFMachineDisks.grow(targets, layout: layout) { _ in }
                return "grew"
            } catch {
                return String(describing: error)
            }
        }
        let shrink = await refusal([.os: 16 << 30])
        XCTAssertTrue(shrink.contains("never shrunk"), shrink)
        XCTAssertFalse(FileManager.default.fileExists(atPath: leftover.path), "an interrupted grow's clone stays")
        let noCache = await refusal([.cache: 16 << 30])
        XCTAssertTrue(noCache.contains("no cache disk"), noCache)
        let noTools = await refusal([.os: 48 << 30])
        XCTAssertTrue(noTools.contains("no e2fsprogs"), noTools)
        XCTAssertEqual(HVFMachineDisks.sizes(.os, layout: layout)?.imageBytes, 32 << 30, "nothing was changed")
        let entries = try FileManager.default.contentsOfDirectory(atPath: root.path)
        XCTAssertFalse(entries.contains { $0.hasPrefix(".grow-") }, "\(entries)")
        let same = await refusal([.os: 32 << 30])
        XCTAssertEqual(same, "grew", "a size equal to the disk's is nothing to do")
    }

    private func sha256Region(_ url: URL, offset: UInt64, count: Int) throws -> String {
        let handle = try FileHandle(forReadingFrom: url)
        defer { try? handle.close() }
        try handle.seek(toOffset: offset)
        let bytes = try XCTUnwrap(try handle.read(upToCount: count))
        return SHA256.hash(data: bytes).map { String(format: "%02x", $0) }.joined()
    }

    private func writeMarker(_ marker: Data, to url: URL, offset: UInt64) throws {
        let handle = try FileHandle(forWritingTo: url)
        defer { try? handle.close() }
        try handle.seek(toOffset: offset)
        handle.write(marker)
    }

    private func installStubMaintenanceAssets(script: String) throws {
        let fm = FileManager.default
        let e2fs = layout.tools.appendingPathComponent("e2fsprogs")
        try fm.createDirectory(at: e2fs, withIntermediateDirectories: true)
        try fm.createDirectory(at: layout.logsDirectory, withIntermediateDirectories: true)
        try fm.createDirectory(at: layout.runDirectory, withIntermediateDirectories: true)
        for path in [layout.kernel, layout.initrd, e2fs.appendingPathComponent("resize2fs")] {
            XCTAssertTrue(fm.createFile(atPath: path.path, contents: Data("stub".utf8)))
        }
        XCTAssertEqual(chmod(e2fs.appendingPathComponent("resize2fs").path, 0o755), 0)
        try Data(script.utf8).write(to: layout.vmm)
        XCTAssertEqual(chmod(layout.vmm.path, 0o755), 0)
        try HVFMachineConfig().save(to: layout.config)
    }

    func testExt4SixtyFourBitSuperblockAndLocksRefuseUnsafeGrow() async throws {
        // 64-bit ext4 superblock (> 16 TiB block count via high 32-bit word at 0x150).
        let big = root.appendingPathComponent("big64.ext4")
        FileManager.default.createFile(atPath: big.path, contents: nil)
        let handle = try FileHandle(forWritingTo: big)
        var sb = [UInt8](repeating: 0, count: 1024)
        sb[0x38] = 0x53
        sb[0x39] = 0xEF
        sb[0x18] = 2  // 4 KiB blocks
        sb[0x60] = 0x80  // INCOMPAT_64BIT
        sb[0x150] = 1  // high 32 bits = 1 -> 2^32 blocks * 4096 = 16 TiB
        try handle.seek(toOffset: 1024)
        handle.write(Data(sb))
        try handle.close()
        XCTAssertEqual(HVFMachineDisks.ext4Bytes(big), (1 as UInt64) << 44)

        // Running supervisor or active updateLock must refuse before touching disk.ext4.
        try image(layout.disk, bytes: 1 << 30, fsBytes: 1 << 30)
        let supLock = try XCTUnwrap(try HVFFileLock.acquire(layout.supervisorLock, wait: .zero))
        do {
            try await HVFMachineDisks.grow([.os: 2 << 30], layout: layout) { _ in }
            XCTFail("expected running machine to refuse grow")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("is running"), error.localizedDescription)
        }
        supLock.release()

        let updLock = try XCTUnwrap(try HVFFileLock.acquire(layout.updateLock, wait: .zero))
        do {
            try await HVFMachineDisks.grow([.os: 2 << 30], layout: layout) { _ in }
            XCTFail("expected held updateLock to refuse grow")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("payload update"), error.localizedDescription)
        }
        updLock.release()

        // Non-ext4 disk is refused cleanly.
        let corrupt = root.appendingPathComponent("disk.ext4")
        try Data(count: 8192).write(to: corrupt)
        do {
            try await HVFMachineDisks.grow([.os: 2 << 30], layout: layout) { _ in }
            XCTFail("expected non-ext4 disk to be refused")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("not an ext4 disk"), error.localizedDescription)
        }
    }

    func testGrowPreservesChecksumsOnSuccessAndRecoversCleanlyOnFailure() async throws {
        let initialSize: UInt64 = 1 << 30  // 1 GiB sparse
        let targetSize: UInt64 = 2 << 30  // 2 GiB sparse
        try image(layout.disk, bytes: initialSize, fsBytes: initialSize)
        let payload = Data("micropod-disk-integrity-payload-checksum-marker".utf8)
        let markerOffset: UInt64 = 65536
        try writeMarker(payload, to: layout.disk, offset: markerOffset)
        let expectedHash = try sha256Region(layout.disk, offset: markerOffset, count: payload.count)

        // 1. Maintenance boot failure (e.g. guest disk full / interrupted) leaves original disk untouched.
        try installStubMaintenanceAssets(
            script: """
                #!/bin/sh
                echo "MICROPOD_DISK_GROW_FAILED no space left on device"
                exit 1
                """)
        do {
            try await HVFMachineDisks.grow([.os: targetSize], layout: layout) { _ in }
            XCTFail("expected failed maintenance boot to throw")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("no space left on device"), error.localizedDescription)
        }
        XCTAssertEqual(HVFMachineDisks.sizes(.os, layout: layout)?.imageBytes, initialSize)
        XCTAssertEqual(try sha256Region(layout.disk, offset: markerOffset, count: payload.count), expectedHash)
        let dirEntries = try FileManager.default.contentsOfDirectory(atPath: root.path)
        XCTAssertFalse(dirEntries.contains { $0.hasPrefix(".grow-") })

        // 2. Maintenance boot reports OK without updating superblock -> atomic promotion refused, original intact.
        try installStubMaintenanceAssets(
            script: """
                #!/bin/sh
                echo "MICROPOD_DISK_GROW_OK noop"
                exit 0
                """)
        do {
            try await HVFMachineDisks.grow([.os: targetSize], layout: layout) { _ in }
            XCTFail("expected mismatched superblock size to refuse promotion")
        } catch {
            XCTAssertTrue(
                error.localizedDescription.contains("filesystem is not the new size"), error.localizedDescription)
        }
        XCTAssertEqual(HVFMachineDisks.sizes(.os, layout: layout)?.imageBytes, initialSize)
        XCTAssertEqual(try sha256Region(layout.disk, offset: markerOffset, count: payload.count), expectedHash)

        // 3. Successful maintenance boot updates clone superblock -> atomic swap preserves payload checksum.
        let targetBlocks = targetSize / 4096
        try installStubMaintenanceAssets(
            script: """
                #!/bin/sh
                clone=""
                while [ $# -gt 0 ]; do
                    if [ "$1" = "--cache-disk" ]; then clone="$2"; shift 2; else shift; fi
                done
                /usr/bin/python3 - "$clone" \(targetBlocks) <<'PY'
                import struct, sys
                path, blocks = sys.argv[1], int(sys.argv[2])
                with open(path, "r+b") as f:
                    f.seek(1024 + 0x04)
                    f.write(struct.pack("<I", blocks))
                PY
                echo "MICROPOD_DISK_GROW_OK resized to 2.0 GiB"
                exit 0
                """)
        let grown = try await HVFMachineDisks.grow([.os: targetSize], layout: layout) { _ in }
        XCTAssertEqual(grown.count, 1)
        XCTAssertEqual(grown[0].disk, .os)
        XCTAssertEqual(grown[0].after.imageBytes, targetSize)
        XCTAssertEqual(grown[0].after.filesystemBytes, targetSize)
        XCTAssertEqual(try sha256Region(layout.disk, offset: markerOffset, count: payload.count), expectedHash)
        let finalEntries = try FileManager.default.contentsOfDirectory(atPath: root.path)
        XCTAssertFalse(finalEntries.contains { $0.hasPrefix(".grow-") })
    }
}
