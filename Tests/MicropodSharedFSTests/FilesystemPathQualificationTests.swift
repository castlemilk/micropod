import Darwin
import Foundation
import XCTest

@testable import MicropodSharedFS

final class FilesystemPathQualificationTests: XCTestCase {
    private var root: URL!

    override func setUpWithError() throws {
        root = FileManager.default.temporaryDirectory
            .appendingPathComponent("fs-path-qual-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        if let root {
            try? FileManager.default.removeItem(at: root)
        }
    }

    private func makeFixture(name: String) throws -> (workspace: URL, staging: URL) {
        let outside = root.appendingPathComponent("outside-secret-\(name).txt")
        try Data("host-only-secret".utf8).write(to: outside)

        let workspace = root.appendingPathComponent("workspace-\(name)", isDirectory: true)
        let staging = root.appendingPathComponent("staging-\(name)", isDirectory: true)
        try FileManager.default.createDirectory(at: workspace, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(at: staging, withIntermediateDirectories: true)

        let seed = workspace.appendingPathComponent("seed.txt")
        try Data("seed-v1".utf8).write(to: seed)
        try FileManager.default.createSymbolicLink(
            atPath: workspace.appendingPathComponent("in-root-link").path,
            withDestinationPath: "seed.txt")
        try FileManager.default.createSymbolicLink(
            atPath: workspace.appendingPathComponent("escape-link").path,
            withDestinationPath: outside.path)
        return (workspace, staging)
    }

    func testAllHostGuestFilesystemPathsPassUnifiedFixtureAndDistinctContracts() throws {
        var receipts: [HostGuestFSPathMode: FSPathQualificationReceipt] = [:]

        for mode in HostGuestFSPathMode.allCases {
            let (workspace, staging) = try makeFixture(name: mode.rawValue)
            let receipt = try FilesystemPathQualifier.qualify(
                mode: mode,
                sourceRoot: workspace,
                stagingParent: staging,
                grantedRoots: [workspace]
            )
            XCTAssertTrue(receipt.passed, "Mode \(mode.rawValue) failed qualification: \(receipt)")
            XCTAssertEqual(receipt.staleReadsObserved, 0)
            XCTAssertTrue(receipt.symlinkContainmentVerified)
            XCTAssertTrue(receipt.chmodPreserved)
            XCTAssertTrue(receipt.coherenceVerified)
            XCTAssertTrue(receipt.teardownCleaned)
            receipts[mode] = receipt
        }

        // Explicit coherence & durability contracts are distinct (never interchangeable caches).
        XCTAssertTrue(receipts[.directBind]!.contract.guestWritesVisibleOnHost)
        XCTAssertFalse(receipts[.apfsOverlay]!.contract.guestWritesVisibleOnHost)
        XCTAssertTrue(receipts[.sandboxRO]!.contract.readOnly)
        XCTAssertGreaterThan(receipts[.sharedFS]!.metrics.postBurstReclaimedBytes, 0)
        XCTAssertGreaterThan(receipts[.apfsOverlay]!.metrics.postBurstReclaimedBytes, 0)
    }

    func testGrantValidatorRejectsUngrantedPathsMissingSourceAndTraversalEscapes() throws {
        let (workspace, _) = try makeFixture(name: "grants")
        let missing = workspace.appendingPathComponent("does-not-exist")

        XCTAssertThrowsError(
            try HostMountGrantValidator.validateMountSource(
                URL(fileURLWithPath: "/Volumes/External"),
                grantedRoots: [workspace])
        ) { err in
            guard case FSPathQualificationError.rootDenied = err else {
                return XCTFail("Expected rootDenied, got \(err)")
            }
        }

        XCTAssertThrowsError(
            try HostMountGrantValidator.validateMountSource(missing, grantedRoots: [workspace])
        ) { err in
            guard case FSPathQualificationError.missingSource = err else {
                return XCTFail("Expected missingSource, got \(err)")
            }
        }

        XCTAssertThrowsError(
            try HostMountGrantValidator.resolveConfinedChild(
                base: workspace, relativePath: "../outside-secret-grants.txt")
        ) { err in
            guard case FSPathQualificationError.pathEscape = err else {
                return XCTFail("Expected pathEscape, got \(err)")
            }
        }
    }

    func testFasterStaleReadOrIgnoredChmodFailsPolicyRecommendation() {
        let baseMetrics = FSPathProfileMetrics(
            metadataStatNanos: 1000,
            smallFileWriteNanos: 2000,
            sequentialWriteNanos: 5000,
            sequentialReadNanos: 4000,
            durableFsyncNanos: 8000,
            noChangeScanNanos: 1500,
            oneFileChangeSyncNanos: 3000,
            postBurstReclaimedBytes: 262_144
        )
        let fastMetrics = FSPathProfileMetrics(
            metadataStatNanos: 100,
            smallFileWriteNanos: 200,
            sequentialWriteNanos: 500,
            sequentialReadNanos: 400,
            durableFsyncNanos: 800,
            noChangeScanNanos: 150,
            oneFileChangeSyncNanos: 300,
            postBurstReclaimedBytes: 262_144
        )

        let baseline = FSPathQualificationReceipt(
            mode: .directBind,
            contract: .contract(for: .directBind),
            readOnlyEnforced: true,
            symlinkContainmentVerified: true,
            chmodPreserved: true,
            coherenceVerified: true,
            teardownCleaned: true,
            staleReadsObserved: 0,
            metrics: baseMetrics,
            hostEnvironment: "macOS-APFS-arm64"
        )

        // Faster stale read MUST fail qualification & recommendation!
        let staleFast = FSPathQualificationReceipt(
            mode: .sharedFS,
            contract: .contract(for: .sharedFS),
            readOnlyEnforced: true,
            symlinkContainmentVerified: true,
            chmodPreserved: true,
            coherenceVerified: true,
            teardownCleaned: true,
            staleReadsObserved: 1,
            metrics: fastMetrics,
            hostEnvironment: "macOS-APFS-arm64"
        )
        XCTAssertFalse(staleFast.passed)
        XCTAssertFalse(
            FilesystemPathQualifier.shouldRecommendPolicy(baseline: baseline, candidate: staleFast))

        // Faster candidate that silently drops chmod MUST also fail!
        let ignoredChmod = FSPathQualificationReceipt(
            mode: .sharedFS,
            contract: .contract(for: .sharedFS),
            readOnlyEnforced: true,
            symlinkContainmentVerified: true,
            chmodPreserved: false,
            coherenceVerified: true,
            teardownCleaned: true,
            staleReadsObserved: 0,
            metrics: fastMetrics,
            hostEnvironment: "macOS-APFS-arm64"
        )
        XCTAssertFalse(ignoredChmod.passed)
        XCTAssertFalse(
            FilesystemPathQualifier.shouldRecommendPolicy(
                baseline: baseline, candidate: ignoredChmod))

        // Coherent, chmod-preserving, faster candidate is recommended cleanly.
        let cleanFast = FSPathQualificationReceipt(
            mode: .sharedFS,
            contract: .contract(for: .sharedFS),
            readOnlyEnforced: true,
            symlinkContainmentVerified: true,
            chmodPreserved: true,
            coherenceVerified: true,
            teardownCleaned: true,
            staleReadsObserved: 0,
            metrics: fastMetrics,
            hostEnvironment: "macOS-APFS-arm64"
        )
        XCTAssertTrue(cleanFast.passed)
        XCTAssertTrue(
            FilesystemPathQualifier.shouldRecommendPolicy(baseline: baseline, candidate: cleanFast))
    }
}
