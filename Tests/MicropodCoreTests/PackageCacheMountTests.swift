import Foundation
import XCTest

@testable import MicropodCore

private final class ConcurrencyTracker: @unchecked Sendable {
    private let lock = NSLock()
    private var active = 0
    private var maxActive = 0
    private var order: [Int] = []

    func enter(_ id: Int) {
        lock.withLock {
            active += 1
            if active > maxActive { maxActive = active }
            order.append(id)
        }
    }

    func leave() {
        lock.withLock {
            active -= 1
        }
    }

    func snapshot() -> (maxActive: Int, order: [Int]) {
        lock.withLock { (maxActive, order) }
    }
}

final class PackageCacheMountTests: XCTestCase {
    private var tempRoot: URL!

    override func setUpWithError() throws {
        tempRoot = URL(fileURLWithPath: "/tmp")
            .appendingPathComponent("mp-pkgcache-\(UUID().uuidString.prefix(8))", isDirectory: true)
        try FileManager.default.createDirectory(at: tempRoot, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        if let tempRoot {
            try? FileManager.default.removeItem(at: tempRoot)
        }
    }

    func testLockedSerializesPrivateIsolatesAndSharedScopesStrictly() async throws {
        let coordinator = try PackageCacheCoordinator(
            rootDirectory: tempRoot.appendingPathComponent("builder-a", isDirectory: true),
            remoteStoreDirectory: tempRoot.appendingPathComponent("remote", isDirectory: true))

        let key = try PackageCacheKey(
            cacheID: "go-mod", trustNamespace: "org-app-main",
            platform: "linux/arm64", toolchain: "go1.24")

        // World-writable mode is refused so shared caches never silently become globally writable.
        XCTAssertThrowsError(
            try PackageCacheMountSpec(
                key: key, trustTier: .trusted, sharing: .shared, mode: 0o777))

        // 1. Locked writers serialize strictly per (namespace, cacheID, platform, toolchain).
        let lockedSpec = try PackageCacheMountSpec(
            key: key, trustTier: .trusted, sharing: .locked, creatorUID: 1000, creatorGID: 1000, mode: 0o750)
        let tracker = ConcurrencyTracker()
        try await withThrowingTaskGroup(of: Void.self) { group in
            for idx in 0..<4 {
                group.addTask {
                    try await coordinator.withMount(lockedSpec) { lease in
                        tracker.enter(idx)
                        try await Task.sleep(for: .milliseconds(25))
                        let marker = lease.workingDirectory.appendingPathComponent("writer-\(idx).txt")
                        try Data("w-\(idx)".utf8).write(to: marker)
                        tracker.leave()
                    }
                }
            }
            try await group.waitForAll()
        }
        let stats = tracker.snapshot()
        XCTAssertEqual(stats.maxActive, 1, "locked writers must strictly serialize")
        XCTAssertEqual(stats.order.count, 4)

        // 2. Private writers get isolated working directories and never collide.
        let privateSpec = try PackageCacheMountSpec(
            key: key, trustTier: .trusted, sharing: .private, creatorUID: 1000, creatorGID: 1000, mode: 0o750)
        let lease1 = try await coordinator.acquireMount(privateSpec)
        let lease2 = try await coordinator.acquireMount(privateSpec)
        XCTAssertTrue(lease1.isIsolatedCopy)
        XCTAssertTrue(lease2.isIsolatedCopy)
        XCTAssertNotEqual(lease1.workingDirectory.path, lease2.workingDirectory.path)
        try Data("from-1".utf8).write(to: lease1.workingDirectory.appendingPathComponent("only-1.txt"))
        XCTAssertFalse(
            FileManager.default.fileExists(
                atPath: lease2.workingDirectory.appendingPathComponent("only-1.txt").path))
        await coordinator.releaseMount(lease1)
        await coordinator.releaseMount(lease2)
        // Discarded private writes do not pollute the shared working dir.
        XCTAssertFalse(
            FileManager.default.fileExists(
                atPath: coordinator.workingDirectory(for: key).appendingPathComponent("only-1.txt").path))

        // 3. Shared mode scopes strictly by namespace (never one global writable directory).
        let otherKey = try PackageCacheKey(
            cacheID: "go-mod", trustNamespace: "org-app-pr-42",
            platform: "linux/arm64", toolchain: "go1.24")
        let sharedA = try PackageCacheMountSpec(key: key, trustTier: .trusted, sharing: .shared, mode: 0o750)
        let sharedB = try PackageCacheMountSpec(key: otherKey, trustTier: .untrusted, sharing: .shared, mode: 0o750)
        let dirA = try await coordinator.withMount(sharedA) { $0.workingDirectory }
        let dirB = try await coordinator.withMount(sharedB) { $0.workingDirectory }
        XCTAssertNotEqual(dirA.path, dirB.path)
    }

    func testFailedBuildPreservesMutableWritesWhileIncompleteExportNeverPublishes() async throws {
        let builderRoot = tempRoot.appendingPathComponent("builder-fail", isDirectory: true)
        let remoteRoot = tempRoot.appendingPathComponent("remote-fail", isDirectory: true)
        let coordinator = try PackageCacheCoordinator(
            rootDirectory: builderRoot, remoteStoreDirectory: remoteRoot)

        let key = try PackageCacheKey(
            cacheID: "cargo-target", trustNamespace: "repo-main",
            platform: "linux/arm64", toolchain: "rust1.85")
        let spec = try PackageCacheMountSpec(key: key, trustTier: .trusted, sharing: .locked, mode: 0o750)

        // Seed and publish verified generation v1.
        try await coordinator.withMount(spec) { lease in
            try Data("compiled-v1".utf8).write(
                to: lease.workingDirectory.appendingPathComponent("libcore.rlib"))
        }
        let gen1 = try await coordinator.publishGeneration(
            from: coordinator.workingDirectory(for: key), spec: spec)

        // Failed build writes partial artifact to mutable cache mount; no blanket rollback.
        struct SimulatedBuildFailure: Error {}
        do {
            try await coordinator.withMount(spec) { lease in
                try Data("partial-compile".utf8).write(
                    to: lease.workingDirectory.appendingPathComponent("partial.o"))
                throw SimulatedBuildFailure()
            }
            XCTFail("expected simulated build failure")
        } catch is SimulatedBuildFailure {}

        let partialPath = coordinator.workingDirectory(for: key).appendingPathComponent("partial.o").path
        XCTAssertTrue(
            FileManager.default.fileExists(atPath: partialPath),
            "mutable cache-mount writes must persist after a failed build")

        // An interrupted/failed export never publishes and leaves gen1 addressable.
        struct SimulatedExportInterrupt: Error {}
        do {
            _ = try await coordinator.publishGeneration(
                from: coordinator.workingDirectory(for: key),
                spec: spec,
                faultHookBeforeCommit: { throw SimulatedExportInterrupt() })
            XCTFail("expected simulated export interruption")
        } catch is SimulatedExportInterrupt {}

        let currentAfterInterrupt = try await coordinator.currentGeneration(
            namespace: "repo-main", cacheID: "cargo-target")
        XCTAssertEqual(currentAfterInterrupt?.generationID, gen1.generationID)
        XCTAssertEqual(currentAfterInterrupt?.files.map(\.relativePath), ["libcore.rlib"])

        // Owner restart: fresh coordinator instance still sees gen1 cleanly and cleans temp staging.
        let restarted = try PackageCacheCoordinator(
            rootDirectory: tempRoot.appendingPathComponent("builder-after-restart", isDirectory: true),
            remoteStoreDirectory: remoteRoot)
        let receipt = try await restarted.restoreForBuilder(spec: spec)
        XCTAssertTrue(receipt.packageCacheRestored)
        XCTAssertEqual(receipt.generationID, gen1.generationID)
        XCTAssertEqual(receipt.verifiedFileCount, 1)
    }

    func testUntrustedCannotPromoteToTrustedEvenWithDeduplicatedBlobs() async throws {
        let remoteRoot = tempRoot.appendingPathComponent("remote-trust", isDirectory: true)
        let trustedBuilder = try PackageCacheCoordinator(
            rootDirectory: tempRoot.appendingPathComponent("trusted-builder", isDirectory: true),
            remoteStoreDirectory: remoteRoot)
        let untrustedBuilder = try PackageCacheCoordinator(
            rootDirectory: tempRoot.appendingPathComponent("untrusted-builder", isDirectory: true),
            remoteStoreDirectory: remoteRoot)

        let trustedKey = try PackageCacheKey(
            cacheID: "npm-cache", trustNamespace: "repo-main",
            platform: "linux/arm64", toolchain: "node22")
        let trustedSpec = try PackageCacheMountSpec(
            key: trustedKey, trustTier: .trusted, sharing: .locked, mode: 0o750)
        try await trustedBuilder.withMount(trustedSpec) { lease in
            try Data("trusted-package-tarball".utf8).write(
                to: lease.workingDirectory.appendingPathComponent("pkg.tgz"))
        }
        let trustedGen = try await trustedBuilder.publishGeneration(
            from: trustedBuilder.workingDirectory(for: trustedKey), spec: trustedSpec)

        // Untrusted PR builder can read trusted baseline when explicitly authorized.
        let prKey = try PackageCacheKey(
            cacheID: "npm-cache", trustNamespace: "repo-pr-99",
            platform: "linux/arm64", toolchain: "node22")
        let prSpec = try PackageCacheMountSpec(
            key: prKey, trustTier: .untrusted, sharing: .locked, mode: 0o750)
        let readReceipt = try await untrustedBuilder.restoreForBuilder(
            spec: prSpec, allowedReadNamespaces: ["repo-main"])
        XCTAssertTrue(readReceipt.packageCacheRestored)
        XCTAssertEqual(readReceipt.resolvedNamespace, "repo-main")
        XCTAssertEqual(readReceipt.generationID, trustedGen.generationID)

        // Untrusted job CANNOT promote into trusted namespace even with identical deduplicated blobs.
        do {
            _ = try await untrustedBuilder.publishGeneration(
                from: untrustedBuilder.workingDirectory(for: prKey),
                spec: prSpec,
                targetNamespace: "repo-main",
                targetTrustTier: .trusted)
            XCTFail("untrusted promotion into trusted namespace must be refused")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("permissionDenied"))
        }

        // Untrusted job CAN publish into its own untrusted namespace.
        let prGen = try await untrustedBuilder.publishGeneration(
            from: untrustedBuilder.workingDirectory(for: prKey), spec: prSpec)
        XCTAssertEqual(prGen.key.trustNamespace, "repo-pr-99")
        XCTAssertEqual(prGen.trustTier, .untrusted)

        // Unrelated namespace cannot access repo-main without authorization.
        let otherKey = try PackageCacheKey(
            cacheID: "npm-cache", trustNamespace: "other-project",
            platform: "linux/arm64", toolchain: "node22")
        let otherSpec = try PackageCacheMountSpec(
            key: otherKey, trustTier: .untrusted, sharing: .locked, mode: 0o750)
        let otherReceipt = try await untrustedBuilder.restoreForBuilder(spec: otherSpec)
        XCTAssertFalse(otherReceipt.packageCacheRestored)
        XCTAssertEqual(otherReceipt.source, .coldMiss)
    }

    func testRestoreValidationUIDModeOfflineMissCorruptQuotaAndPhases() async throws {
        let remoteRoot = tempRoot.appendingPathComponent("remote-verify", isDirectory: true)
        let builder1 = try PackageCacheCoordinator(
            rootDirectory: tempRoot.appendingPathComponent("b1", isDirectory: true),
            remoteStoreDirectory: remoteRoot)

        let keyV1 = try PackageCacheKey(
            cacheID: "swift-pm", trustNamespace: "micropod-main",
            platform: "linux/arm64", toolchain: "swift6.2", lockfileDigest: "sha256:lock-v1")
        let specV1 = try PackageCacheMountSpec(
            key: keyV1, trustTier: .trusted, sharing: .locked,
            creatorUID: 501, creatorGID: 20, mode: 0o750, quotaBytes: 4096)

        // 1. Cold miss: --cache-from solver hit alone is NEVER reported as package-cache restoration.
        let coldReceipt = try await builder1.restoreForBuilder(spec: specV1, solverCacheFromHit: true)
        XCTAssertFalse(coldReceipt.packageCacheRestored)
        XCTAssertTrue(coldReceipt.solverCacheFromHit)
        XCTAssertEqual(coldReceipt.source, .coldMiss)
        XCTAssertEqual(coldReceipt.measurement.phase, .cold)

        // Populate working dir and verify quota check fails when exceeded.
        do {
            try await builder1.withMount(specV1) { lease in
                try Data(repeating: 0xAB, count: 5000).write(
                    to: lease.workingDirectory.appendingPathComponent("too-big.bin"))
            }
            XCTFail("expected quota exceeded")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("resourceExhausted"))
        }
        try FileManager.default.removeItem(
            at: builder1.workingDirectory(for: keyV1).appendingPathComponent("too-big.bin"))

        try await builder1.withMount(specV1) { lease in
            let nestedDir = lease.workingDirectory.appendingPathComponent("objs", isDirectory: true)
            try FileManager.default.createDirectory(at: nestedDir, withIntermediateDirectories: true)
            try Data("cached-object-payload".utf8).write(to: nestedDir.appendingPathComponent("main.o"))
        }
        let published = try await builder1.publishGeneration(
            from: builder1.workingDirectory(for: keyV1), spec: specV1)

        // 2. Local warm phase (works offline too).
        let warmReceipt = try await builder1.restoreForBuilder(spec: specV1, offlineMode: true)
        XCTAssertTrue(warmReceipt.packageCacheRestored)
        XCTAssertEqual(warmReceipt.source, .localWarm)
        XCTAssertEqual(warmReceipt.measurement.phase, .localWarm)
        XCTAssertTrue(warmReceipt.offlineMode)

        // 3. Fresh builder offline cold miss succeeds cleanly without remote access.
        let offlineBuilder = try PackageCacheCoordinator(
            rootDirectory: tempRoot.appendingPathComponent("b-offline", isDirectory: true),
            remoteStoreDirectory: remoteRoot)
        let offlineMiss = try await offlineBuilder.restoreForBuilder(spec: specV1, offlineMode: true)
        XCTAssertFalse(offlineMiss.packageCacheRestored)
        XCTAssertEqual(offlineMiss.source, .coldMiss)
        XCTAssertTrue(offlineMiss.offlineMode)

        // 4. Fresh builder remote restore succeeds with verified files.
        let freshBuilder = try PackageCacheCoordinator(
            rootDirectory: tempRoot.appendingPathComponent("b-fresh", isDirectory: true),
            remoteStoreDirectory: remoteRoot)
        let remoteReceipt = try await freshBuilder.restoreForBuilder(spec: specV1)
        XCTAssertTrue(remoteReceipt.packageCacheRestored)
        XCTAssertEqual(remoteReceipt.source, .verifiedGeneration)
        XCTAssertEqual(remoteReceipt.generationID, published.generationID)
        XCTAssertEqual(remoteReceipt.measurement.phase, .freshBuilderRemoteRestore)
        XCTAssertGreaterThanOrEqual(remoteReceipt.verifiedFileCount, 1)

        // 5. UID/mode mismatch is refused under strict ownership validation.
        let wrongUIDSpec = try PackageCacheMountSpec(
            key: keyV1, trustTier: .trusted, sharing: .locked,
            creatorUID: 1000, creatorGID: 1000, mode: 0o750)
        let uidBuilder = try PackageCacheCoordinator(
            rootDirectory: tempRoot.appendingPathComponent("b-uid", isDirectory: true),
            remoteStoreDirectory: remoteRoot)
        do {
            _ = try await uidBuilder.restoreForBuilder(spec: wrongUIDSpec, strictOwnership: true)
            XCTFail("expected UID/GID mismatch refusal")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("failedPrecondition"))
        }

        // 6. Lockfile and toolchain invalidation are measured separately.
        let newLockKey = try PackageCacheKey(
            cacheID: "swift-pm", trustNamespace: "micropod-main",
            platform: "linux/arm64", toolchain: "swift6.2", lockfileDigest: "sha256:lock-v2")
        let newLockSpec = try PackageCacheMountSpec(
            key: newLockKey, trustTier: .trusted, sharing: .locked,
            creatorUID: 501, creatorGID: 20, mode: 0o750)
        let lockInvalidReceipt = try await freshBuilder.restoreForBuilder(
            spec: newLockSpec, solverCacheFromHit: true)
        XCTAssertFalse(lockInvalidReceipt.packageCacheRestored)
        XCTAssertTrue(lockInvalidReceipt.solverCacheFromHit)
        XCTAssertEqual(lockInvalidReceipt.source, .invalidatedLockfile)
        XCTAssertEqual(lockInvalidReceipt.measurement.phase, .lockfileInvalidation)

        let newToolchainKey = try PackageCacheKey(
            cacheID: "swift-pm", trustNamespace: "micropod-main",
            platform: "linux/arm64", toolchain: "swift6.3", lockfileDigest: "sha256:lock-v1")
        let newToolchainSpec = try PackageCacheMountSpec(
            key: newToolchainKey, trustTier: .trusted, sharing: .locked,
            creatorUID: 501, creatorGID: 20, mode: 0o750)
        let toolchainInvalidReceipt = try await freshBuilder.restoreForBuilder(spec: newToolchainSpec)
        XCTAssertFalse(toolchainInvalidReceipt.packageCacheRestored)
        XCTAssertEqual(toolchainInvalidReceipt.source, .invalidatedToolchain)
        XCTAssertEqual(toolchainInvalidReceipt.measurement.phase, .toolchainInvalidation)

        // 7. Corrupt remote blob is detected before touching target directory.
        let blobHash = try XCTUnwrap(published.files.first?.sha256)
        let blobPath = remoteRoot.appendingPathComponent("blobs", isDirectory: true)
            .appendingPathComponent(blobHash)
        try Data("corrupted-remote-bytes".utf8).write(to: blobPath)
        let corruptBuilder = try PackageCacheCoordinator(
            rootDirectory: tempRoot.appendingPathComponent("b-corrupt", isDirectory: true),
            remoteStoreDirectory: remoteRoot)
        do {
            _ = try await corruptBuilder.restoreForBuilder(spec: specV1)
            XCTFail("expected corrupt blob detection")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("dataLoss"))
        }
    }

    func testSecretSSHAndSessionMountsAreExcludedFromSnapshotsAndExports() async throws {
        let coordinator = try PackageCacheCoordinator(
            rootDirectory: tempRoot.appendingPathComponent("b-sec", isDirectory: true),
            remoteStoreDirectory: tempRoot.appendingPathComponent("r-sec", isDirectory: true))

        let cacheKey = try PackageCacheKey(
            cacheID: "pip-cache", trustNamespace: "app-main",
            platform: "linux/arm64", toolchain: "py3.13")
        let secretKey = try PackageCacheKey(
            cacheID: "npmrc", trustNamespace: "app-main",
            platform: "linux/arm64", toolchain: "py3.13")
        let sshKey = try PackageCacheKey(
            cacheID: "default-ssh", trustNamespace: "app-main",
            platform: "linux/arm64", toolchain: "py3.13")
        let sessionKey = try PackageCacheKey(
            cacheID: "build-session", trustNamespace: "app-main",
            platform: "linux/arm64", toolchain: "py3.13")

        let cacheSpec = try PackageCacheMountSpec(
            key: cacheKey, trustTier: .trusted, sharing: .locked, mountKind: .cache)
        let secretSpec = try PackageCacheMountSpec(
            key: secretKey, trustTier: .trusted, sharing: .private, mountKind: .secret)
        let sshSpec = try PackageCacheMountSpec(
            key: sshKey, trustTier: .trusted, sharing: .private, mountKind: .ssh)
        let sessionSpec = try PackageCacheMountSpec(
            key: sessionKey, trustTier: .trusted, sharing: .private, mountKind: .session)

        let filtered = PackageCacheCoordinator.filterSnapshotMounts([cacheSpec, secretSpec, sshSpec, sessionSpec])
        XCTAssertEqual(filtered.eligible.map(\.key.cacheID), ["pip-cache"])
        XCTAssertEqual(filtered.excluded, ["secret:npmrc", "ssh:default-ssh", "session:build-session"])

        try await coordinator.withMount(cacheSpec) { lease in
            try Data("wheel-data".utf8).write(to: lease.workingDirectory.appendingPathComponent("pkg.whl"))
        }
        let manifest = try await coordinator.publishGeneration(
            from: coordinator.workingDirectory(for: cacheKey),
            spec: cacheSpec,
            activeMounts: [cacheSpec, secretSpec, sshSpec, sessionSpec])
        XCTAssertEqual(manifest.excludedMounts, ["secret:npmrc", "ssh:default-ssh", "session:build-session"])
        XCTAssertTrue(manifest.workloadContentNotice.contains("workload-controlled content"))

        // Direct publish/acquire/restore against secret, ssh, or session mount is always refused.
        for forbidden in [secretSpec, sshSpec, sessionSpec] {
            do {
                _ = try await coordinator.publishGeneration(
                    from: tempRoot, spec: forbidden)
                XCTFail("expected refusal for \(forbidden.mountKind)")
            } catch {
                XCTAssertTrue(error.localizedDescription.contains("invalidArgument"))
            }
            do {
                _ = try await coordinator.acquireMount(forbidden)
                XCTFail("expected acquire refusal for \(forbidden.mountKind)")
            } catch {
                XCTAssertTrue(error.localizedDescription.contains("invalidArgument"))
            }
            do {
                _ = try await coordinator.restoreForBuilder(spec: forbidden)
                XCTFail("expected restore refusal for \(forbidden.mountKind)")
            } catch {
                XCTAssertTrue(error.localizedDescription.contains("invalidArgument"))
            }
        }
    }
}
