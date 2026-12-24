import Foundation
import XCTest

@testable import MicropodRuntime

final class HVFAutoDiskGrowTests: XCTestCase {
    private let gib: UInt64 = 1 << 30

    func testGrowsOSDiskWhenGuestLowAndHostAPFSHasHeadroom() {
        let policy = HVFAutoDiskGrowPolicy()
        // Gamma-128GB scenario: 1.8 TiB host SSD with 415 GiB free (15% reserve = 270 GiB -> 145 GiB headroom),
        // 128 GiB OS disk down to 15.8 GiB free (< 15% = 19.2 GiB low water).
        let decision = policy.decide(
            disk: .os,
            guestTotal: 128 * gib,
            guestFree: 15 * gib,
            currentImageBytes: 128 * gib,
            hostTotal: 1800 * gib,
            hostFree: 415 * gib)
        XCTAssertEqual(decision, .grow(targetBytes: 160 * gib, deltaBytes: 32 * gib))
    }

    func testProtectsHostMacWhenAPFSFreeSpaceIsBelowReserve() {
        let policy = HVFAutoDiskGrowPolicy()
        // Gamma-64GB scenario: 926 GiB host SSD with 75 GiB free (< 15% reserve = 138.9 GiB).
        // Must refuse to grow so macOS is never starved.
        let decision = policy.decide(
            disk: .cache,
            guestTotal: 32 * gib,
            guestFree: 8 * gib,
            currentImageBytes: 32 * gib,
            hostTotal: 926 * gib,
            hostFree: 75 * gib)
        guard case .skip(let reason) = decision else {
            return XCTFail("expected skip when host APFS is below reserve, got \(decision)")
        }
        XCTAssertTrue(reason.contains("host APFS headroom insufficient"), "unexpected reason: \(reason)")
    }

    func testSkipsWhenPendingGrowAlreadyCoversTargetOrAtCap() {
        let policy = HVFAutoDiskGrowPolicy()
        let pending = policy.decide(
            disk: .os,
            guestTotal: 128 * gib,
            guestFree: 10 * gib,
            currentImageBytes: 128 * gib,
            hostTotal: 1800 * gib,
            hostFree: 415 * gib,
            pendingTargetBytes: 160 * gib)
        guard case .skip(let pendingReason) = pending else {
            return XCTFail("expected skip when pending grow covers target, got \(pending)")
        }
        XCTAssertTrue(pendingReason.contains("already queued"))

        let capped = policy.decide(
            disk: .cache,
            guestTotal: 256 * gib,
            guestFree: 10 * gib,
            currentImageBytes: 256 * gib,
            hostTotal: 1800 * gib,
            hostFree: 500 * gib)
        guard case .skip(let capReason) = capped else {
            return XCTFail("expected skip at cap, got \(capped)")
        }
        XCTAssertTrue(capReason.contains("cap"))
    }

    func testSupportsOnlineGrowDetectsSparseSuper2FeatureFlag() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("mp-autogrow-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }

        func writeSuperblock(name: String, compat: UInt32) throws -> URL {
            var img = Data(count: 4096)
            // ext4 magic 0xEF53 at 1024 + 0x38
            img[1024 + 0x38] = 0x53
            img[1024 + 0x39] = 0xEF
            // s_feature_compat at 1024 + 0x5C
            img[1024 + 0x5C] = UInt8(compat & 0xFF)
            img[1024 + 0x5D] = UInt8((compat >> 8) & 0xFF)
            img[1024 + 0x5E] = UInt8((compat >> 16) & 0xFF)
            img[1024 + 0x5F] = UInt8((compat >> 24) & 0xFF)
            let url = dir.appendingPathComponent(name)
            try img.write(to: url)
            return url
        }

        let onlineCapable = try writeSuperblock(name: "online.ext4", compat: 0x001C)  // resize_inode, no sparse_super2
        let legacySparse2 = try writeSuperblock(name: "legacy.ext4", compat: 0x020C)  // sparse_super2 set
        XCTAssertTrue(HVFMachineDisks.supportsOnlineGrow(onlineCapable))
        XCTAssertFalse(HVFMachineDisks.supportsOnlineGrow(legacySparse2))
    }

    func testQueuePendingGrowPersistsMonotonicTargetInResourcesRecord() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("mp-autogrow-rec-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }
        let layout = HVFMachineLayout(root: dir)
        try FileManager.default.createDirectory(at: layout.runDirectory, withIntermediateDirectories: true)

        try HVFAutoDiskGrower.queuePendingGrow(disk: .os, targetBytes: 160 * gib, layout: layout)
        XCTAssertEqual(try HVFMachineResources.loadRecord(layout).disks["os"], 160 * gib)

        // Smaller target must not downgrade a queued larger target.
        try HVFAutoDiskGrower.queuePendingGrow(disk: .os, targetBytes: 140 * gib, layout: layout)
        XCTAssertEqual(try HVFMachineResources.loadRecord(layout).disks["os"], 160 * gib)
    }
}
