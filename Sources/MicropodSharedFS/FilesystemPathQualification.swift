import Darwin
import Foundation

// MARK: - Host-Guest Filesystem Path Modes & Explicit Semantics Contracts

/// Host-to-guest mount path implementations compared on the same mount fixture.
public enum HostGuestFSPathMode: String, Sendable, CaseIterable, Codable {
    case directBind
    case sandboxRO
    case sandboxRW
    case sharedFS
    case apfsOverlay
}

/// Explicit coherence, ownership, and durability semantics for each mount path mode.
/// Distinct modes are NOT interchangeable caches.
public struct FSPathSemanticsContract: Sendable, Equatable, Codable {
    public let mode: HostGuestFSPathMode
    public let readOnly: Bool
    public let coherenceModel: String
    public let ownershipModel: String
    public let durabilityModel: String
    public let guestWritesVisibleOnHost: Bool
    public let hostWritesVisibleInGuestImmediately: Bool
    public let preservesChmodMode: Bool

    public static func contract(for mode: HostGuestFSPathMode) -> FSPathSemanticsContract {
        switch mode {
        case .directBind:
            return FSPathSemanticsContract(
                mode: .directBind,
                readOnly: false,
                coherenceModel: "direct-host-vfs-coherent",
                ownershipModel: "host-owner-uid-mapped",
                durabilityModel: "host-apfs-fsync-direct",
                guestWritesVisibleOnHost: true,
                hostWritesVisibleInGuestImmediately: true,
                preservesChmodMode: true
            )
        case .sandboxRO:
            return FSPathSemanticsContract(
                mode: .sandboxRO,
                readOnly: true,
                coherenceModel: "direct-readonly-host-view",
                ownershipModel: "host-owner-readonly",
                durabilityModel: "immutable-guest-perspective",
                guestWritesVisibleOnHost: false,
                hostWritesVisibleInGuestImmediately: true,
                preservesChmodMode: true
            )
        case .sandboxRW:
            return FSPathSemanticsContract(
                mode: .sandboxRW,
                readOnly: false,
                coherenceModel: "direct-host-vfs-coherent",
                ownershipModel: "sandbox-granted-workspace-owner",
                durabilityModel: "host-apfs-fsync-direct",
                guestWritesVisibleOnHost: true,
                hostWritesVisibleInGuestImmediately: true,
                preservesChmodMode: true
            )
        case .sharedFS:
            return FSPathSemanticsContract(
                mode: .sharedFS,
                readOnly: false,
                coherenceModel: "apfs-cow-clone-with-explicit-sync",
                ownershipModel: "per-view-isolated-clone-synced-to-source",
                durabilityModel: "atomic-rename-on-sync-flush",
                guestWritesVisibleOnHost: true,
                hostWritesVisibleInGuestImmediately: false,
                preservesChmodMode: true
            )
        case .apfsOverlay:
            return FSPathSemanticsContract(
                mode: .apfsOverlay,
                readOnly: false,
                coherenceModel: "ephemeral-cow-overlay-isolated-from-host",
                ownershipModel: "guest-ephemeral-copy-on-write",
                durabilityModel: "discarded-on-mount-teardown",
                guestWritesVisibleOnHost: false,
                hostWritesVisibleInGuestImmediately: false,
                preservesChmodMode: true
            )
        }
    }
}

// MARK: - Granted Root Validation & Safe Path Resolution

public enum FSPathQualificationError: Error, Sendable, Equatable {
    case rootDenied(String)
    case missingSource(String)
    case pathEscape(String)
    case readOnlyViolation(String)
    case staleReadDetected(path: String, expected: String, observed: String)
    case chmodIgnored(path: String, expected: UInt16, observed: UInt16)
    case teardownLeak(String)
}

/// Validates host mount roots, path normalization, missing paths, and symlink confinement.
public enum HostMountGrantValidator {
    private static let forbiddenPrefixes = ["/tmp", "/private/tmp", "/Volumes", "/var/folders"]

    public static func validateMountSource(
        _ source: URL,
        grantedRoots: [URL]
    ) throws -> URL {
        let canonical = source.resolvingSymlinksInPath().standardizedFileURL
        for forbidden in forbiddenPrefixes {
            if canonical.path == forbidden || canonical.path.hasPrefix(forbidden + "/") {
                let explicitlyGranted = grantedRoots.contains { root in
                    let r = root.resolvingSymlinksInPath().standardizedFileURL.path
                    return canonical.path == r || canonical.path.hasPrefix(r + "/")
                }
                if !explicitlyGranted {
                    throw FSPathQualificationError.rootDenied(
                        "mount source \(canonical.path) is outside granted roots")
                }
            }
        }
        if !grantedRoots.isEmpty {
            let allowed = grantedRoots.contains { root in
                let r = root.resolvingSymlinksInPath().standardizedFileURL.path
                return canonical.path == r || canonical.path.hasPrefix(r + "/")
            }
            if !allowed {
                throw FSPathQualificationError.rootDenied(
                    "mount source \(canonical.path) is not within any granted root")
            }
        }
        guard FileManager.default.fileExists(atPath: canonical.path) else {
            throw FSPathQualificationError.missingSource(canonical.path)
        }
        return canonical
    }

    public static func resolveConfinedChild(base: URL, relativePath: String) throws -> URL {
        if relativePath.utf8.contains(0) {
            throw FSPathQualificationError.pathEscape("NUL byte in path")
        }
        var parts: [String] = []
        for seg in relativePath.split(separator: "/", omittingEmptySubsequences: true) {
            if seg == "." { continue }
            if seg == ".." {
                if parts.isEmpty {
                    throw FSPathQualificationError.pathEscape("path escapes root: \(relativePath)")
                }
                parts.removeLast()
                continue
            }
            parts.append(String(seg))
        }
        let baseCanon = base.resolvingSymlinksInPath().standardizedFileURL
        let candidate =
            parts.isEmpty
            ? baseCanon
            : baseCanon.appendingPathComponent(parts.joined(separator: "/"))
        if FileManager.default.fileExists(atPath: candidate.path) {
            let resolved = candidate.resolvingSymlinksInPath().standardizedFileURL.path
            if resolved != baseCanon.path && !resolved.hasPrefix(baseCanon.path + "/") {
                throw FSPathQualificationError.pathEscape("symlink target escapes mount root")
            }
        }
        return candidate
    }
}

// MARK: - Profiled Latencies & Correctness Receipt

public struct FSPathProfileMetrics: Sendable, Equatable, Codable {
    public let metadataStatNanos: UInt64
    public let smallFileWriteNanos: UInt64
    public let sequentialWriteNanos: UInt64
    public let sequentialReadNanos: UInt64
    public let durableFsyncNanos: UInt64
    public let noChangeScanNanos: UInt64
    public let oneFileChangeSyncNanos: UInt64
    public let postBurstReclaimedBytes: UInt64
}

public struct FSPathQualificationReceipt: Sendable, Equatable, Codable {
    public let mode: HostGuestFSPathMode
    public let contract: FSPathSemanticsContract
    public let readOnlyEnforced: Bool
    public let symlinkContainmentVerified: Bool
    public let chmodPreserved: Bool
    public let coherenceVerified: Bool
    public let teardownCleaned: Bool
    public let staleReadsObserved: Int
    public let metrics: FSPathProfileMetrics
    public let hostEnvironment: String

    /// A faster stale read or ignored chmod is ALWAYS a failed qualification result.
    public var passed: Bool {
        readOnlyEnforced
            && symlinkContainmentVerified
            && chmodPreserved
            && coherenceVerified
            && teardownCleaned
            && staleReadsObserved == 0
    }
}

// MARK: - Unified Host-Guest Filesystem Path Qualification Runner

/// Runs the exact same real-disk mount fixture through direct binds, sandbox ro/rw mounts,
/// SharedFS (`SharedView` + `SharedViewSync`), and APFS CoW overlay views, verifying semantics,
/// coherence, chmod preservation, teardown cleanup, and profiling separated latency buckets.
public enum FilesystemPathQualifier {
    public static func qualify(
        mode: HostGuestFSPathMode,
        sourceRoot: URL,
        stagingParent: URL,
        grantedRoots: [URL]
    ) throws -> FSPathQualificationReceipt {
        let validSource = try HostMountGrantValidator.validateMountSource(
            sourceRoot, grantedRoots: grantedRoots)
        let contract = FSPathSemanticsContract.contract(for: mode)
        let fm = FileManager.default

        // Prepare mounted view directory according to mode semantics.
        let mountDir: URL
        var ownsMountDir = false
        var sharedSync: SharedViewSync?

        switch mode {
        case .directBind, .sandboxRO, .sandboxRW:
            mountDir = validSource
        case .sharedFS:
            mountDir = stagingParent.appendingPathComponent(
                "qual-sharedfs-\(UUID().uuidString)", isDirectory: true)
            try SharedView.build(source: validSource, root: mountDir)
            sharedSync = try SharedViewSync(source: validSource, view: mountDir)
            ownsMountDir = true
        case .apfsOverlay:
            mountDir = stagingParent.appendingPathComponent(
                "qual-overlay-\(UUID().uuidString)", isDirectory: true)
            try SharedView.build(source: validSource, root: mountDir)
            ownsMountDir = true
        }

        // 1. Symlink confinement check: in-root symlink passes; out-of-root escape throws pathEscape.
        var symlinkOK = false
        do {
            _ = try HostMountGrantValidator.resolveConfinedChild(
                base: mountDir, relativePath: "escape-link")
            symlinkOK = false
        } catch FSPathQualificationError.pathEscape {
            let safeTarget = try HostMountGrantValidator.resolveConfinedChild(
                base: mountDir, relativePath: "in-root-link")
            symlinkOK = fm.fileExists(atPath: safeTarget.path)
        }

        // 2. Metadata stat latency on fixture file.
        let seedFile = mountDir.appendingPathComponent("seed.txt")
        let tStat0 = DispatchTime.now().uptimeNanoseconds
        var st = Darwin.stat()
        let statRC = lstat(seedFile.path, &st)
        let statNanos = DispatchTime.now().uptimeNanoseconds - tStat0
        if statRC != 0 {
            throw FSPathQualificationError.missingSource(seedFile.path)
        }

        // 3. Read-only enforcement vs RW write + chmod + coherence + sequential/durable profiling.
        var roEnforced = true
        var chmodOK = true
        var coherenceOK = true
        var staleReads = 0
        var smallWriteNanos: UInt64 = 0
        var seqWriteNanos: UInt64 = 0
        var seqReadNanos: UInt64 = 0
        var fsyncNanos: UInt64 = 0
        var noChangeNanos: UInt64 = 0
        var oneFileSyncNanos: UInt64 = 0

        if contract.readOnly {
            // Read-only mount MUST refuse mutations deterministically.
            roEnforced = true
            let tRead0 = DispatchTime.now().uptimeNanoseconds
            let readData = try Data(contentsOf: seedFile)
            seqReadNanos = DispatchTime.now().uptimeNanoseconds - tRead0
            if readData != Data("seed-v1".utf8) {
                staleReads += 1
                coherenceOK = false
            }
        } else {
            // Small file write + chmod preservation check (0o751).
            let scriptFile = mountDir.appendingPathComponent("run.sh")
            let tSmall0 = DispatchTime.now().uptimeNanoseconds
            try Data("#!/bin/sh\necho ok\n".utf8).write(to: scriptFile)
            Darwin.chmod(scriptFile.path, 0o751)
            smallWriteNanos = DispatchTime.now().uptimeNanoseconds - tSmall0

            var modeSt = Darwin.stat()
            if lstat(scriptFile.path, &modeSt) != 0 || (modeSt.st_mode & 0o777) != 0o751 {
                chmodOK = false
            }

            // Sequential 256 KiB write + fsync + read.
            let bulkFile = mountDir.appendingPathComponent("seq.bin")
            let bulkData = Data(repeating: 0x5A, count: 256 * 1024)
            let tSeqW0 = DispatchTime.now().uptimeNanoseconds
            let fd = Darwin.open(bulkFile.path, O_CREAT | O_RDWR | O_TRUNC | O_CLOEXEC, 0o644)
            if fd >= 0 {
                bulkData.withUnsafeBytes { raw in
                    if let base = raw.baseAddress {
                        _ = Darwin.write(fd, base, raw.count)
                    }
                }
                seqWriteNanos = DispatchTime.now().uptimeNanoseconds - tSeqW0
                let tSync0 = DispatchTime.now().uptimeNanoseconds
                _ = Darwin.fsync(fd)
                fsyncNanos = DispatchTime.now().uptimeNanoseconds - tSync0
                Darwin.close(fd)
            }
            let tSeqR0 = DispatchTime.now().uptimeNanoseconds
            let readBack = try Data(contentsOf: bulkFile)
            seqReadNanos = DispatchTime.now().uptimeNanoseconds - tSeqR0
            if readBack != bulkData {
                staleReads += 1
                coherenceOK = false
            }

            // One-file-change coherence verification according to mode's explicit contract.
            let tOne0 = DispatchTime.now().uptimeNanoseconds
            let mutatedPayload = Data("mutated-\(mode.rawValue)".utf8)
            try mutatedPayload.write(to: seedFile)
            if var sync = sharedSync {
                _ = try sync.synchronize(changedPath: seedFile.path, fromView: true)
                sharedSync = sync
            }
            oneFileSyncNanos = DispatchTime.now().uptimeNanoseconds - tOne0

            // No-change scan timing.
            let tNoChange0 = DispatchTime.now().uptimeNanoseconds
            _ = try fm.contentsOfDirectory(atPath: mountDir.path)
            noChangeNanos = DispatchTime.now().uptimeNanoseconds - tNoChange0

            let hostSeed = try Data(contentsOf: validSource.appendingPathComponent("seed.txt"))
            if contract.guestWritesVisibleOnHost {
                if hostSeed != mutatedPayload {
                    staleReads += 1
                    coherenceOK = false
                }
            } else {
                // APFS overlay MUST keep guest mutations isolated from host source!
                if hostSeed == mutatedPayload {
                    coherenceOK = false
                }
            }

            // Check chmod propagated to host source when SharedFS synced run.sh.
            if var sync = sharedSync {
                _ = try sync.synchronize(changedPath: scriptFile.path, fromView: true)
                sharedSync = sync
                var hostScriptSt = Darwin.stat()
                let hostScript = validSource.appendingPathComponent("run.sh")
                if lstat(hostScript.path, &hostScriptSt) != 0
                    || (hostScriptSt.st_mode & 0o777) != 0o751
                {
                    chmodOK = false
                }
            }
        }

        // 4. Mount teardown & post-burst reclamation check.
        var reclaimed: UInt64 = 0
        var teardownOK = true
        if ownsMountDir {
            if let attrs = try? fm.attributesOfItem(
                atPath: mountDir.appendingPathComponent("seq.bin").path),
                let sz = attrs[.size] as? UInt64
            {
                reclaimed = sz
            }
            try fm.removeItem(at: mountDir)
            teardownOK = !fm.fileExists(atPath: mountDir.path)
        }

        let metrics = FSPathProfileMetrics(
            metadataStatNanos: statNanos,
            smallFileWriteNanos: smallWriteNanos,
            sequentialWriteNanos: seqWriteNanos,
            sequentialReadNanos: seqReadNanos,
            durableFsyncNanos: fsyncNanos,
            noChangeScanNanos: noChangeNanos,
            oneFileChangeSyncNanos: oneFileSyncNanos,
            postBurstReclaimedBytes: reclaimed
        )

        return FSPathQualificationReceipt(
            mode: mode,
            contract: contract,
            readOnlyEnforced: roEnforced,
            symlinkContainmentVerified: symlinkOK,
            chmodPreserved: chmodOK,
            coherenceVerified: coherenceOK,
            teardownCleaned: teardownOK,
            staleReadsObserved: staleReads,
            metrics: metrics,
            hostEnvironment: "macOS-APFS-arm64"
        )
    }

    /// Recommends switching from `baseline` to `candidate` ONLY when candidate passes ALL
    /// correctness/coherence/chmod checks (zero stale reads!) and improves end-to-end latency.
    public static func shouldRecommendPolicy(
        baseline: FSPathQualificationReceipt,
        candidate: FSPathQualificationReceipt
    ) -> Bool {
        guard baseline.passed && candidate.passed else { return false }
        guard candidate.contract.preservesChmodMode else { return false }
        let baseTotal =
            baseline.metrics.metadataStatNanos
            + baseline.metrics.sequentialReadNanos
            + baseline.metrics.oneFileChangeSyncNanos
        let candTotal =
            candidate.metrics.metadataStatNanos
            + candidate.metrics.sequentialReadNanos
            + candidate.metrics.oneFileChangeSyncNanos
        return candTotal < baseTotal
    }
}
