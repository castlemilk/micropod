import Darwin
import Foundation
import XCTest
import os

@testable import MicropodSharedFS

final class SharedViewCloneTests: XCTestCase {
    private func tempDir(_ tag: String) throws -> URL {
        let url = FileManager.default.temporaryDirectory
            .appendingPathComponent("sharedview-clone-\(tag)-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        return url
    }

    private func setXattr(_ name: String, value: String, on url: URL) throws {
        let data = Data(value.utf8)
        let rc = data.withUnsafeBytes { ptr in
            setxattr(url.path, name, ptr.baseAddress, ptr.count, 0, 0)
        }
        XCTAssertEqual(rc, 0, "setxattr(\(name)) failed with errno=\(errno)")
    }

    private func getXattr(_ name: String, on url: URL) -> String? {
        let size = getxattr(url.path, name, nil, 0, 0, 0)
        guard size >= 0 else { return nil }
        var buf = [UInt8](repeating: 0, count: size)
        let read = buf.withUnsafeMutableBytes { ptr in
            getxattr(url.path, name, ptr.baseAddress, size, 0, 0)
        }
        guard read >= 0 else { return nil }
        return String(decoding: buf.prefix(read), as: UTF8.self)
    }

    private func makeFixtureTree(_ root: URL) throws {
        try Data("ignored.tmp\n".utf8).write(to: root.appendingPathComponent(".dockerignore"))
        try Data("skip me".utf8).write(to: root.appendingPathComponent("ignored.tmp"))

        let binDir = root.appendingPathComponent("bin")
        try FileManager.default.createDirectory(at: binDir, withIntermediateDirectories: true)
        let script = binDir.appendingPathComponent("tool.sh")
        try Data("#!/bin/sh\necho hi\n".utf8).write(to: script)
        try FileManager.default.setAttributes(
            [
                .posixPermissions: 0o755,
                .modificationDate: Date(timeIntervalSince1970: 1_700_000_000),
            ],
            ofItemAtPath: script.path)
        try setXattr("com.micropod.test", value: "preserved-meta", on: script)

        let payload = root.appendingPathComponent("data.bin")
        try Data(repeating: 0x5A, count: 320 * 1024).write(to: payload)
        try FileManager.default.setAttributes([.posixPermissions: 0o640], ofItemAtPath: payload.path)
    }

    func testSuccessfulPerFileClonePerformsZeroFallbackIOAndPreservesMetadata() throws {
        let base = try tempDir("fastpath")
        defer { try? FileManager.default.removeItem(at: base) }
        let src = base.appendingPathComponent("src")
        let dst = base.appendingPathComponent("view")
        try FileManager.default.createDirectory(at: src, withIntermediateDirectories: true)
        try makeFixtureTree(src)

        let counts = OSAllocatedUnfairLock(initialState: (clones: 0, cloneHits: 0, fallbacks: 0))
        let driver = SharedFileCopyDriver(
            cloneFile: { from, to in
                let ok = SharedFileCopyDriver.system.cloneFile(from, to)
                counts.withLock {
                    $0.clones += 1
                    if ok { $0.cloneHits += 1 }
                }
                return ok
            },
            fallbackCopy: { from, to in
                counts.withLock { $0.fallbacks += 1 }
                try SharedFileCopyDriver.system.fallbackCopy(from, to)
            }
        )

        try SharedView.build(source: src, root: dst, driver: driver)

        let observed = counts.withLock { $0 }
        // .dockerignore, bin/tool.sh, data.bin (ignored.tmp excluded)
        XCTAssertEqual(observed.clones, 3)
        XCTAssertEqual(observed.cloneHits, 3, "APFS clonefile should succeed for all 3 regular files")
        XCTAssertEqual(observed.fallbacks, 0, "successful per-file clone must never fall back to Data read/write")

        XCTAssertFalse(FileManager.default.fileExists(atPath: dst.appendingPathComponent("ignored.tmp").path))
        let dstScript = dst.appendingPathComponent("bin/tool.sh")
        XCTAssertEqual(try Data(contentsOf: dstScript), Data("#!/bin/sh\necho hi\n".utf8))
        let attrs = try FileManager.default.attributesOfItem(atPath: dstScript.path)
        XCTAssertEqual((attrs[.posixPermissions] as? NSNumber)?.intValue, 0o755)
        XCTAssertEqual(getXattr("com.micropod.test", on: dstScript), "preserved-meta")
    }

    func testForcedCloneFailureInvokesSingleBoundedMetadataPreservingFallback() throws {
        let base = try tempDir("fallback")
        defer { try? FileManager.default.removeItem(at: base) }
        let src = base.appendingPathComponent("src")
        let dst = base.appendingPathComponent("view")
        try FileManager.default.createDirectory(at: src, withIntermediateDirectories: true)
        try makeFixtureTree(src)

        let counts = OSAllocatedUnfairLock(initialState: (clones: 0, fallbacks: 0))
        let driver = SharedFileCopyDriver(
            cloneFile: { _, _ in
                counts.withLock { $0.clones += 1 }
                return false
            },
            fallbackCopy: { from, to in
                counts.withLock { $0.fallbacks += 1 }
                try SharedFileCopyDriver.system.fallbackCopy(from, to)
            }
        )

        try SharedView.build(source: src, root: dst, driver: driver)

        let observed = counts.withLock { $0 }
        XCTAssertEqual(observed.clones, 3)
        XCTAssertEqual(observed.fallbacks, 3, "forced clone failure must invoke exactly one fallback per file")

        let dstScript = dst.appendingPathComponent("bin/tool.sh")
        XCTAssertEqual(try Data(contentsOf: dstScript), Data("#!/bin/sh\necho hi\n".utf8))
        let attrs = try FileManager.default.attributesOfItem(atPath: dstScript.path)
        XCTAssertEqual((attrs[.posixPermissions] as? NSNumber)?.intValue, 0o755)
        let mtime = try XCTUnwrap(attrs[.modificationDate] as? Date)
        XCTAssertEqual(mtime.timeIntervalSince1970, 1_700_000_000, accuracy: 1.0)
        XCTAssertEqual(getXattr("com.micropod.test", on: dstScript), "preserved-meta")

        let dstPayload = dst.appendingPathComponent("data.bin")
        XCTAssertEqual(try Data(contentsOf: dstPayload), Data(repeating: 0x5A, count: 320 * 1024))
        let payloadAttrs = try FileManager.default.attributesOfItem(atPath: dstPayload.path)
        XCTAssertEqual((payloadAttrs[.posixPermissions] as? NSNumber)?.intValue, 0o640)
    }

    func testFailedFallbackLeavesSourceAndExistingDestinationUntouched() throws {
        struct InjectedCopyError: Error {}
        let base = try tempDir("error-isolation")
        defer { try? FileManager.default.removeItem(at: base) }
        let src = base.appendingPathComponent("src")
        let dst = base.appendingPathComponent("view")
        try FileManager.default.createDirectory(at: src, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(at: dst, withIntermediateDirectories: true)
        try makeFixtureTree(src)

        let sentinel = dst.appendingPathComponent("existing.txt")
        try Data("original-destination".utf8).write(to: sentinel)

        let driver = SharedFileCopyDriver(
            cloneFile: { _, _ in false },
            fallbackCopy: { from, to in
                if from.lastPathComponent == "data.bin" {
                    throw InjectedCopyError()
                }
                try SharedFileCopyDriver.system.fallbackCopy(from, to)
            }
        )

        XCTAssertThrowsError(try SharedView.build(source: src, root: dst, driver: driver))

        // Existing destination directory and sentinel must survive failed staged build.
        XCTAssertEqual(try Data(contentsOf: sentinel), Data("original-destination".utf8))
        // Source remains untouched.
        XCTAssertEqual(
            try Data(contentsOf: src.appendingPathComponent("bin/tool.sh")), Data("#!/bin/sh\necho hi\n".utf8))
        // No leaked staging directories remain in parent.
        let parentEntries = try FileManager.default.contentsOfDirectory(atPath: base.path)
        XCTAssertFalse(parentEntries.contains(where: { $0.hasPrefix(".sharedview-staging-") }), "\(parentEntries)")

        // Direct cloneOrCopy failure over an existing file leaves the destination file intact.
        let directFail = SharedFileCopyDriver(
            cloneFile: { _, _ in false },
            fallbackCopy: { _, _ in throw InjectedCopyError() }
        )
        XCTAssertThrowsError(
            try cloneOrCopy(from: src.appendingPathComponent("data.bin"), to: sentinel, driver: directFail))
        XCTAssertEqual(try Data(contentsOf: sentinel), Data("original-destination".utf8))
    }

    func testConcurrentIgnoreFilteredBuildsDoNotInterfere() async throws {
        let base = try tempDir("concurrent")
        defer { try? FileManager.default.removeItem(at: base) }
        let src = base.appendingPathComponent("src")
        try FileManager.default.createDirectory(at: src, withIntermediateDirectories: true)
        try makeFixtureTree(src)

        try await withThrowingTaskGroup(of: URL.self) { group in
            for idx in 0..<8 {
                let view = base.appendingPathComponent("view-\(idx)")
                group.addTask {
                    try SharedView.build(source: src, root: view)
                    return view
                }
            }
            for try await view in group {
                XCTAssertEqual(
                    try Data(contentsOf: view.appendingPathComponent("data.bin")),
                    Data(repeating: 0x5A, count: 320 * 1024))
                XCTAssertFalse(FileManager.default.fileExists(atPath: view.appendingPathComponent("ignored.tmp").path))
            }
        }
    }
}
