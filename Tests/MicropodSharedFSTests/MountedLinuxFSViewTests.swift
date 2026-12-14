import Darwin
import Foundation
import XCTest

@testable import MicropodSharedFS

final class MountedLinuxFSViewTests: XCTestCase {
    private var tempRoot: URL!

    override func setUpWithError() throws {
        tempRoot = FileManager.default.temporaryDirectory
            .appendingPathComponent("mounted-linux-fs-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: tempRoot, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        if let tempRoot {
            try? FileManager.default.removeItem(at: tempRoot)
        }
    }

    // MARK: - 1. Frontend Selection, Entitlements & Rollout Matrix Gate

    func testFrontendSelectionEntitlementsAndRolloutMatrixGate() throws {
        // Primary: Apple FSKit on macOS 15.4+ / 26+ when entitled.
        let primary = MountedFSFrontendSpec.recommended(
            macOSMajor: 26, macOSMinor: 0, hasFSKitEntitlement: true)
        XCTAssertEqual(primary?.kind, .fskit)
        XCTAssertEqual(primary?.requiredEntitlements, ["com.apple.developer.fskit.fsmodule"])
        XCTAssertEqual(primary?.requiresKernelExtension, false)
        XCTAssertEqual(primary?.requiresThirdPartyDriver, false)
        XCTAssertEqual(primary?.isCopyOrBrowserUI, false)

        // Fallback: loopback NFSv3 on unentitled CLI/dev builds or macOS 14.x.
        let unentitled = MountedFSFrontendSpec.recommended(
            macOSMajor: 26, macOSMinor: 0, hasFSKitEntitlement: false)
        XCTAssertEqual(unentitled?.kind, .loopbackNFSv3)
        XCTAssertEqual(unentitled?.requiredEntitlements, [])
        XCTAssertEqual(unentitled?.requiresKernelExtension, false)
        XCTAssertEqual(unentitled?.isCopyOrBrowserUI, false)

        let macOS14 = MountedFSFrontendSpec.recommended(
            macOSMajor: 14, macOSMinor: 6, hasFSKitEntitlement: true)
        XCTAssertEqual(macOS14?.kind, .loopbackNFSv3)

        let unsupported = MountedFSFrontendSpec.recommended(
            macOSMajor: 13, macOSMinor: 6, hasFSKitEntitlement: false)
        XCTAssertNil(unsupported)

        // Copy / file-browser UI must never masquerade as a mounted reverse filesystem.
        let fakeBrowserFrontend = MountedFSFrontendSpec(
            kind: .fskit,
            minMacOSMajor: 15,
            minMacOSMinor: 4,
            requiredEntitlements: [],
            trustRequirement: "none",
            mountOptionsSummary: "file-browser",
            isCopyOrBrowserUI: true
        )
        let backend = InMemoryTreeReverseFSBackend()
        XCTAssertThrowsError(try MountedLinuxFSView(frontend: fakeBrowserFrontend, backend: backend)) {
            err in
            guard case MountedLinuxFSError.invalidArgument = err else {
                return XCTFail("Expected invalidArgument, got \(err)")
            }
        }

        // Rollout gate on filesystem matrix blocks when any criterion is incomplete.
        let incompleteGate = ReverseFSMatrixGate(
            sharedFSSemanticsQualified: true,
            reverseMetadataInvalidationVerified: true,
            traversal50kVerified: false,
            boundedResourcesVerified: true,
            frontendTrustVerified: false
        )
        XCTAssertFalse(incompleteGate.isRolloutAllowed)
        XCTAssertEqual(incompleteGate.blockingReasons.count, 2)
        XCTAssertThrowsError(
            try MountedLinuxFSView(frontend: .fskitSpec, backend: backend, gate: incompleteGate)
        ) { err in
            guard case MountedLinuxFSError.rolloutBlocked(let reasons) = err else {
                return XCTFail("Expected rolloutBlocked, got \(err)")
            }
            XCTAssertEqual(reasons.count, 2)
        }

        // All 5 matrix gates green permits initialization.
        let passingGate = ReverseFSMatrixGate(
            sharedFSSemanticsQualified: true,
            reverseMetadataInvalidationVerified: true,
            traversal50kVerified: true,
            boundedResourcesVerified: true,
            frontendTrustVerified: true
        )
        XCTAssertTrue(passingGate.isRolloutAllowed)
        XCTAssertTrue(passingGate.blockingReasons.isEmpty)
        let view = try MountedLinuxFSView(frontend: .fskitSpec, backend: backend, gate: passingGate)
        XCTAssertEqual(view.frontend.kind, .fskit)
    }

    // MARK: - 2. Real POSIX Disk Operations, Finder Workflows, Xattrs & Authorization

    func testPOSIXOperationsFinderWorkflowsXattrsAndAuthorizationOnRealDisk() throws {
        let rwDir = tempRoot.appendingPathComponent("guest-workspace", isDirectory: true)
        let roDir = tempRoot.appendingPathComponent("guest-etc", isDirectory: true)
        let outsideFile = tempRoot.appendingPathComponent("host-secret.txt")
        try FileManager.default.createDirectory(at: rwDir, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(at: roDir, withIntermediateDirectories: true)
        try Data("host-secret-never-expose".utf8).write(to: outsideFile)
        try Data("nameserver 1.1.1.1\n".utf8).write(to: roDir.appendingPathComponent("resolv.conf"))

        // Plant a malicious symlink inside guest root pointing outside the exported root.
        let escapeLink = rwDir.appendingPathComponent("escape-link")
        try FileManager.default.createSymbolicLink(
            atPath: escapeLink.path, withDestinationPath: outsideFile.path)

        let backend = LocalDirectoryReverseFSBackend(roots: [
            "workspace": rwDir,
            "etc": roDir,
        ])
        let view = try MountedLinuxFSView(frontend: .fskitSpec, backend: backend)

        let owner = ReverseFSPrincipal(uid: 501, gid: 20, pid: 1001, clientKind: .finder)
        let intruder = ReverseFSPrincipal(uid: 502, gid: 20, pid: 1002, clientKind: .shell)

        view.registerRoot(
            GuestRootExportPolicy(
                guestID: "ubuntu-dev",
                rootName: "workspace",
                guestBasePath: "/home/dev",
                readOnly: false,
                allowedOwnerUID: owner.uid,
                allowedOwnerGID: owner.gid
            ))
        view.registerRoot(
            GuestRootExportPolicy(
                guestID: "ubuntu-dev",
                rootName: "etc",
                guestBasePath: "/etc",
                readOnly: true,
                allowedOwnerUID: owner.uid,
                allowedOwnerGID: owner.gid
            ))

        // Per-root owner authorization check.
        XCTAssertThrowsError(try view.stat(root: "workspace", path: "", principal: intruder)) { err in
            XCTAssertEqual((err as? MountedLinuxFSError)?.posixErrno, EACCES)
        }

        // Read-only root allows reads/stat/readdir and refuses all mutations with EROFS.
        let resolvData = try view.read(
            root: "etc", path: "resolv.conf", offset: 0, length: 64, principal: owner)
        XCTAssertEqual(resolvData, Data("nameserver 1.1.1.1\n".utf8))
        XCTAssertThrowsError(
            try view.write(
                root: "etc",
                path: "resolv.conf",
                data: Data("mutated".utf8),
                principal: owner)
        ) { err in
            XCTAssertEqual((err as? MountedLinuxFSError)?.posixErrno, EROFS)
        }
        XCTAssertThrowsError(
            try view.acquireLock(
                root: "etc",
                path: "resolv.conf",
                owner: "p1",
                mode: .exclusive,
                principal: owner)
        ) { err in
            XCTAssertEqual((err as? MountedLinuxFSError)?.posixErrno, EROFS)
        }

        // Safe path resolution rejects "..", NUL bytes, and symlink escapes outside root.
        for badPath in ["../host-secret.txt", "sub/../../host-secret.txt", "bad\0name", "escape-link"] {
            XCTAssertThrowsError(try view.stat(root: "workspace", path: badPath, principal: owner)) {
                err in
                XCTAssertEqual(
                    (err as? MountedLinuxFSError)?.posixErrno,
                    EPERM,
                    "Expected EPERM for \(badPath), got \(err)")
            }
        }

        // Finder & shell workflow: mkdir, .DS_Store, file write, xattrs, atomic temp-file-then-rename.
        _ = try view.mkdir(root: "workspace", path: "project", principal: owner)
        _ = try view.write(
            root: "workspace",
            path: "project/.DS_Store",
            data: Data([0x00, 0x00, 0x00, 0x01, 0x42, 0x75, 0x64, 0x31]),
            principal: owner)
        _ = try view.write(
            root: "workspace",
            path: "project/notes.md",
            data: Data("v1-original".utf8),
            truncate: true,
            principal: owner)

        let quarantine = Data("0081;65f0a1b2;Finder;".utf8)
        let customTag = Data("linux-guest-volume".utf8)
        try view.setXattr(
            root: "workspace",
            path: "project/notes.md",
            name: "com.apple.quarantine",
            value: quarantine,
            principal: owner)
        try view.setXattr(
            root: "workspace",
            path: "project/notes.md",
            name: "user.micropod.tag",
            value: customTag,
            principal: owner)
        XCTAssertEqual(
            try view.getXattr(
                root: "workspace", path: "project/notes.md", name: "com.apple.quarantine",
                principal: owner),
            quarantine)
        let xattrs = try view.listXattr(
            root: "workspace", path: "project/notes.md", principal: owner)
        XCTAssertTrue(xattrs.contains("com.apple.quarantine"))
        XCTAssertTrue(xattrs.contains("user.micropod.tag"))

        try view.removeXattr(
            root: "workspace", path: "project/notes.md", name: "com.apple.quarantine",
            principal: owner)
        XCTAssertThrowsError(
            try view.getXattr(
                root: "workspace", path: "project/notes.md", name: "com.apple.quarantine",
                principal: owner)
        ) { err in
            XCTAssertEqual((err as? MountedLinuxFSError)?.posixErrno, ENOATTR)
        }

        // Atomic save workflow: write temp file -> noReplace fails with EEXIST -> replace succeeds.
        _ = try view.write(
            root: "workspace",
            path: "project/.notes.md.tmp",
            data: Data("v2-atomic-save-payload".utf8),
            truncate: true,
            principal: owner)
        XCTAssertThrowsError(
            try view.rename(
                root: "workspace",
                from: "project/.notes.md.tmp",
                to: "project/notes.md",
                options: .noReplace,
                principal: owner)
        ) { err in
            XCTAssertEqual((err as? MountedLinuxFSError)?.posixErrno, EEXIST)
        }

        try view.rename(
            root: "workspace",
            from: "project/.notes.md.tmp",
            to: "project/notes.md",
            options: [],
            principal: owner)
        let finalBytes = try view.read(
            root: "workspace", path: "project/notes.md", offset: 0, length: 128, principal: owner)
        XCTAssertEqual(finalBytes, Data("v2-atomic-save-payload".utf8))

        // Verify batched stat and read RPCs.
        let batchStat = try view.statBatch(
            root: "workspace",
            paths: ["project/notes.md", "project/.DS_Store", "project/missing.txt"],
            principal: owner)
        if case .success(let attr) = batchStat["project/notes.md"] {
            XCTAssertEqual(attr.size, UInt64("v2-atomic-save-payload".utf8.count))
        } else {
            XCTFail("Expected success for project/notes.md")
        }
        if case .failure(let err) = batchStat["project/missing.txt"] {
            XCTAssertEqual(err.posixErrno, ENOENT)
        } else {
            XCTFail("Expected ENOENT for project/missing.txt")
        }

        let batchRead = try view.readBatch(
            root: "workspace",
            requests: [
                ReverseFSReadRequest(path: "project/notes.md", offset: 0, length: 64),
                ReverseFSReadRequest(path: "project/.DS_Store", offset: 0, length: 8),
            ],
            principal: owner)
        XCTAssertEqual(try batchRead["project/notes.md"]?.get(), Data("v2-atomic-save-payload".utf8))
        XCTAssertEqual(try batchRead["project/.DS_Store"]?.get().count, 8)

        // Unlink and confirm parent directory listing refreshes immediately.
        try view.unlink(root: "workspace", path: "project/.DS_Store", principal: owner)
        let dirPage = try view.readdir(root: "workspace", path: "project", principal: owner)
        XCTAssertEqual(dirPage.entries.map(\.name), ["notes.md"])
    }

    // MARK: - 3. POSIX Advisory Locking (flock / fcntl Byte Ranges)

    func testAdvisoryLockingConflictUpgradeRangeAndOwnerCleanup() throws {
        let backend = InMemoryTreeReverseFSBackend()
        backend.seedRoot("data")
        let view = try MountedLinuxFSView(frontend: .loopbackNFSv3Spec, backend: backend)
        view.registerRoot(
            GuestRootExportPolicy(guestID: "arch", rootName: "data", guestBasePath: "/srv/data"))

        _ = try view.write(root: "data", path: "db.sqlite", data: Data(repeating: 0x00, count: 4096))

        // Shared locks from multiple readers coexist.
        try view.acquireLock(root: "data", path: "db.sqlite", owner: "reader-1", mode: .shared)
        try view.acquireLock(root: "data", path: "db.sqlite", owner: "reader-2", mode: .shared)

        // Exclusive lock conflicts with existing shared locks -> EAGAIN.
        XCTAssertThrowsError(
            try view.acquireLock(root: "data", path: "db.sqlite", owner: "writer-1", mode: .exclusive)
        ) { err in
            XCTAssertEqual((err as? MountedLinuxFSError)?.posixErrno, EAGAIN)
        }

        // Release reader-2, then reader-1 upgrades shared -> exclusive cleanly.
        try view.releaseLock(root: "data", path: "db.sqlite", owner: "reader-2")
        try view.acquireLock(root: "data", path: "db.sqlite", owner: "reader-1", mode: .exclusive)

        // Disjoint byte-range exclusive locks coexist on separate file.
        _ = try view.write(root: "data", path: "wal.bin", data: Data(repeating: 0x00, count: 1024))
        try view.acquireLock(
            root: "data",
            path: "wal.bin",
            owner: "proc-a",
            mode: .exclusive,
            range: ReverseFSLockRange(offset: 0, length: 128))
        try view.acquireLock(
            root: "data",
            path: "wal.bin",
            owner: "proc-b",
            mode: .exclusive,
            range: ReverseFSLockRange(offset: 128, length: 128))
        XCTAssertThrowsError(
            try view.acquireLock(
                root: "data",
                path: "wal.bin",
                owner: "proc-c",
                mode: .shared,
                range: ReverseFSLockRange(offset: 64, length: 128))
        ) { err in
            XCTAssertEqual((err as? MountedLinuxFSError)?.posixErrno, EAGAIN)
        }

        // Process teardown releases all held locks cleanly.
        view.releaseAllLocks(forOwner: "reader-1")
        view.releaseAllLocks(forOwner: "proc-a")
        view.releaseAllLocks(forOwner: "proc-b")
        XCTAssertEqual(view.statsSnapshot().activeLockCount, 0)
        try view.acquireLock(root: "data", path: "db.sqlite", owner: "writer-1", mode: .exclusive)
        view.releaseAllLocks(forOwner: "writer-1")
        XCTAssertEqual(view.statsSnapshot().activeLockCount, 0)
    }

    // MARK: - 4. Concurrent Mutation & Reverse Metadata Invalidation (Zero Stale Reads)

    func testConcurrentMutationAndReverseMetadataInvalidationZeroStaleReads() throws {
        let backend = InMemoryTreeReverseFSBackend()
        backend.seedRoot("app")
        let view = try MountedLinuxFSView(
            frontend: .fskitSpec,
            bounds: ReverseFSResourceBounds(
                maxCachedInodes: 256,
                maxCachedDirectories: 32,
                maxQueuedOperations: 128,
                metadataTTLSeconds: 60.0),
            backend: backend)
        view.registerRoot(
            GuestRootExportPolicy(guestID: "ubuntu", rootName: "app", guestBasePath: "/srv/app"))

        _ = try view.write(root: "app", path: "state.json", data: Data("{\"v\":0}".utf8))

        // Warm metadata cache and verify subsequent stat is served from cache without RPC.
        let s0 = try view.stat(root: "app", path: "state.json")
        let rpcsAfterWarm = view.statsSnapshot().backendRPCCount
        let s0Cached = try view.stat(root: "app", path: "state.json")
        XCTAssertEqual(s0Cached, s0)
        XCTAssertEqual(view.statsSnapshot().backendRPCCount, rpcsAfterWarm)
        XCTAssertGreaterThan(view.statsSnapshot().inodeCacheHits, 0)

        // Perform 64 guest-side mutations + reverse invalidations; verify zero stale reads.
        for version in 1...64 {
            let payload = Data("{\"v\":\(version),\"pad\":\"\(String(repeating: "x", count: version))\"}".utf8)
            let expectedAttr = try backend.guestSideMutate(
                rootName: "app", path: "state.json", newData: payload)
            let purged = view.applyInvalidation(
                ReverseInvalidationEvent(
                    sequence: UInt64(version),
                    kind: .pathModified(root: "app", path: "state.json")))
            XCTAssertGreaterThanOrEqual(purged, 1)

            let observedAttr = try view.stat(root: "app", path: "state.json")
            XCTAssertEqual(observedAttr.size, expectedAttr.size)
            XCTAssertEqual(observedAttr.generation, expectedAttr.generation)
            let observedBytes = try view.read(root: "app", path: "state.json", length: 512)
            XCTAssertEqual(observedBytes, payload)
        }

        let stats = view.statsSnapshot()
        XCTAssertEqual(stats.invalidationsApplied, 64)
        XCTAssertGreaterThanOrEqual(stats.invalidationCacheEntriesPurged, 64)
        // Reverse invalidation should stay well below 50ms even under CI load.
        XCTAssertLessThan(stats.maxInvalidationLatencyNanos, 50_000_000)

        // Concurrent host readers/writers stress test.
        final class ErrorBox: @unchecked Sendable {
            private let lock = NSLock()
            private var value: Error?
            func record(_ error: Error) {
                lock.lock()
                if value == nil { value = error }
                lock.unlock()
            }
            var first: Error? {
                lock.lock()
                defer { lock.unlock() }
                return value
            }
        }
        let errorBox = ErrorBox()
        DispatchQueue.concurrentPerform(iterations: 32) { idx in
            do {
                let name = "worker-\(idx % 8).txt"
                let content = Data("worker-\(idx)".utf8)
                _ = try view.write(root: "app", path: name, data: content, truncate: true)
                _ = try view.stat(root: "app", path: name)
                _ = try view.readdir(root: "app", path: "")
            } catch {
                errorBox.record(error)
            }
        }
        XCTAssertNil(errorBox.first)
        XCTAssertEqual(view.statsSnapshot().activeOperations, 0)
    }

    // MARK: - 5. Disconnect, Reconnect, Offline Fail-Fast & Bounded Queue Cap

    func testDisconnectReconnectOfflineFailFastAndBoundedQueue() throws {
        let backend = InMemoryTreeReverseFSBackend()
        backend.seedRoot("vm")
        let view = try MountedLinuxFSView(
            frontend: .fskitSpec,
            bounds: ReverseFSResourceBounds(
                maxCachedInodes: 128,
                maxCachedDirectories: 16,
                maxQueuedOperations: 2,
                maxActiveLocks: 32,
                metadataTTLSeconds: 60.0),
            backend: backend)
        view.registerRoot(
            GuestRootExportPolicy(guestID: "debian", rootName: "vm", guestBasePath: "/workspace"))

        _ = try view.write(root: "vm", path: "file.txt", data: Data("before-disconnect".utf8))
        _ = try view.stat(root: "vm", path: "file.txt")
        _ = try view.readdir(root: "vm", path: "")
        try view.acquireLock(root: "vm", path: "file.txt", owner: "editor", mode: .exclusive)

        XCTAssertGreaterThan(view.statsSnapshot().cachedInodeCount, 0)
        XCTAssertEqual(view.statsSnapshot().activeLockCount, 1)

        // Guest VM stops / vsock drops -> immediate cache & lock purge, ENOTCONN fail-fast.
        view.markDisconnected(reason: "guest vsock closed")
        let offlineStats = view.statsSnapshot()
        XCTAssertEqual(offlineStats.connectionState.phase, .disconnected)
        XCTAssertEqual(offlineStats.cachedInodeCount, 0)
        XCTAssertEqual(offlineStats.cachedDirectoryCount, 0)
        XCTAssertEqual(offlineStats.activeLockCount, 0)
        XCTAssertEqual(offlineStats.activeOperations, 0)

        XCTAssertThrowsError(try view.stat(root: "vm", path: "file.txt")) { err in
            XCTAssertEqual((err as? MountedLinuxFSError)?.posixErrno, ENOTCONN)
        }
        XCTAssertThrowsError(try view.read(root: "vm", path: "file.txt", length: 64)) { err in
            XCTAssertEqual((err as? MountedLinuxFSError)?.posixErrno, ENOTCONN)
        }
        XCTAssertThrowsError(try view.write(root: "vm", path: "file.txt", data: Data("nope".utf8))) {
            err in
            XCTAssertEqual((err as? MountedLinuxFSError)?.posixErrno, ENOTCONN)
        }
        XCTAssertThrowsError(try view.readdir(root: "vm", path: "")) { err in
            XCTAssertEqual((err as? MountedLinuxFSError)?.posixErrno, ENOTCONN)
        }

        // Guest updates file while disconnected, then reconnects -> host immediately observes fresh state.
        try backend.guestSideMutate(
            rootName: "vm", path: "file.txt", newData: Data("after-reconnect-v2".utf8))
        view.reconnect()
        XCTAssertEqual(view.statsSnapshot().connectionState.phase, .connected)
        XCTAssertEqual(view.statsSnapshot().connectionState.generation, 2)
        let afterData = try view.read(root: "vm", path: "file.txt", length: 64)
        XCTAssertEqual(afterData, Data("after-reconnect-v2".utf8))

        // Queue bound verification: cap = 2, 10 concurrent slow RPCs -> excess fail fast with EAGAIN.
        backend.setArtificialDelay(nanoseconds: 25_000_000)  // 25ms per RPC
        defer { backend.setArtificialDelay(nanoseconds: 0) }
        final class QueueCounters: @unchecked Sendable {
            private let lock = NSLock()
            private var ok = 0
            private var exhausted = 0
            func incOK() {
                lock.lock()
                ok += 1
                lock.unlock()
            }
            func incExhausted() {
                lock.lock()
                exhausted += 1
                lock.unlock()
            }
            func snapshot() -> (ok: Int, exhausted: Int) {
                lock.lock()
                defer { lock.unlock() }
                return (ok, exhausted)
            }
        }
        let counters = QueueCounters()
        DispatchQueue.concurrentPerform(iterations: 10) { i in
            do {
                _ = try view.read(root: "vm", path: "file.txt", length: 16 + (i % 4))
                counters.incOK()
            } catch let err as MountedLinuxFSError where err.posixErrno == EAGAIN {
                counters.incExhausted()
            } catch {
                XCTFail("Unexpected error under queue cap: \(error)")
            }
        }
        let (succeededCount, queueExhaustedCount) = counters.snapshot()
        let queueStats = view.statsSnapshot()
        XCTAssertGreaterThan(succeededCount, 0)
        XCTAssertGreaterThan(queueExhaustedCount, 0)
        XCTAssertLessThanOrEqual(queueStats.peakActiveOperations, 2)
        XCTAssertGreaterThan(queueStats.rejectedQueueOperations, 0)
        XCTAssertEqual(queueStats.activeOperations, 0)
    }

    // MARK: - 6. 50,000-File Traversal Correctness, Bounded Cache & Reverse Invalidation

    func test50kFileTraversalBoundedCacheAndReverseInvalidation() throws {
        let backend = InMemoryTreeReverseFSBackend()
        let directories = 100
        let filesPerDirectory = 500
        let expectedFiles = directories * filesPerDirectory  // 50,000 regular files
        let payloadSize = 64

        backend.populateLargeTree(
            rootName: "monorepo",
            directories: directories,
            filesPerDirectory: filesPerDirectory,
            payloadByteLength: payloadSize)

        let cacheCap = 2048
        let dirCacheCap = 64
        let view = try MountedLinuxFSView(
            frontend: .fskitSpec,
            bounds: ReverseFSResourceBounds(
                maxCachedInodes: cacheCap,
                maxCachedDirectories: dirCacheCap,
                maxQueuedOperations: 128,
                metadataTTLSeconds: 30.0),
            backend: backend)
        view.registerRoot(
            GuestRootExportPolicy(
                guestID: "ubuntu-ci",
                rootName: "monorepo",
                guestBasePath: "/src/monorepo"))

        let report = try view.traverseTree(root: "monorepo", pageSize: 512)
        XCTAssertTrue(report.correctnessVerified)
        XCTAssertEqual(report.fileCount, expectedFiles)
        XCTAssertEqual(report.directoryCount, directories)
        XCTAssertEqual(report.symlinkCount, 0)
        XCTAssertEqual(report.totalBytes, UInt64(expectedFiles * payloadSize))

        // Hard resource bounds: inode & directory caches stayed strictly within caps.
        XCTAssertLessThanOrEqual(report.peakCachedInodes, cacheCap)
        XCTAssertGreaterThan(report.cacheEvictionsDelta, 45_000)
        // Batched readdirplus avoids 50,000 per-file stat RPCs (1 root + 100 dir pages = 101 RPCs).
        XCTAssertLessThanOrEqual(report.rpcCountDelta, 250)

        let statsAfterWalk = view.statsSnapshot()
        XCTAssertLessThanOrEqual(statsAfterWalk.cachedInodeCount, cacheCap)
        XCTAssertLessThanOrEqual(statsAfterWalk.peakCachedDirectoryCount, dirCacheCap)

        // Reverse metadata invalidation on a hot cached entry at the end of the 50k walk.
        let targetPath = "dir-099/file-00499.dat"
        let beforeAttr = try view.stat(root: "monorepo", path: targetPath)
        XCTAssertEqual(beforeAttr.size, UInt64(payloadSize))

        let mutatedPayload = Data("guest-updated-inside-50k-tree-no-stale-read".utf8)
        _ = try backend.guestSideMutate(
            rootName: "monorepo", path: targetPath, newData: mutatedPayload)
        let purged = view.applyInvalidation(
            ReverseInvalidationEvent(
                sequence: 1, kind: .pathModified(root: "monorepo", path: targetPath)))
        XCTAssertGreaterThanOrEqual(purged, 1)

        let afterAttr = try view.stat(root: "monorepo", path: targetPath)
        XCTAssertEqual(afterAttr.size, UInt64(mutatedPayload.count))
        XCTAssertEqual(
            try view.read(root: "monorepo", path: targetPath, length: 256),
            mutatedPayload)
    }
}
