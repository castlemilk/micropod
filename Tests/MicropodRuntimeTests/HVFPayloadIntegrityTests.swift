import CryptoKit
import Darwin
import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

final class HVFPayloadIntegrityTests: XCTestCase {
    private var root: URL!
    private var sources: URL!

    override func setUpWithError() throws {
        let tag = UUID().uuidString.prefix(8).lowercased()
        root = URL(fileURLWithPath: "/tmp/mpi-\(tag)")
        sources = URL(fileURLWithPath: "/tmp/mpi-\(tag)-src")
        try FileManager.default.createDirectory(at: sources, withIntermediateDirectories: true)
    }

    override func tearDown() {
        try? HVFPayloadStore.removeTree(root)
        try? HVFPayloadStore.removeTree(sources)
    }

    private func fullAppBundle(tag: String) throws -> URL {
        let fm = FileManager.default
        let app = sources.appendingPathComponent("Micropod-\(tag).app")
        let macOS = app.appendingPathComponent("Contents/MacOS")
        let res = app.appendingPathComponent("Contents/Resources")
        let tools = res.appendingPathComponent("micropod-oci-tools")
        for sub in ["runner/bin", "runner/emulators", "e2fsprogs"] {
            try fm.createDirectory(at: tools.appendingPathComponent(sub), withIntermediateDirectories: true)
        }
        try fm.createDirectory(at: macOS, withIntermediateDirectories: true)
        let vmm = macOS.appendingPathComponent("micropod-vmm")
        try Data("#!/bin/sh\n# \(tag)\n".utf8).write(to: vmm)
        chmod(vmm.path, 0o755)
        try Data("kernel-\(tag)".utf8).write(to: res.appendingPathComponent("vmlinux-hvf"))
        try Data("initrd-\(tag)".utf8).write(to: res.appendingPathComponent("mp-hvf-init.cpio"))
        try Data("#!/bin/sh\n# start \(tag)\n".utf8).write(to: tools.appendingPathComponent("runner/start.sh"))
        for rel in HVFPayloadStore.hashedToolRelativePaths {
            let file = tools.appendingPathComponent(rel)
            try Data("bin-\(rel)-\(tag)".utf8).write(to: file)
            chmod(file.path, 0o755)
        }
        return app
    }

    func testPayloadManifestHashesAllCriticalGuestBinariesAndDetectsTampering() throws {
        let layout = HVFMachineLayout(root: root)
        let app = try fullAppBundle(tag: "v1")
        let manifest = try HVFPayloadStore.stage(
            from: .directory(app), version: "0.15.0", revision: String(repeating: "a", count: 40), layout: layout,
            verifySignature: false)

        for expectedKey in [
            "micropod-vmm", "Image", "mp-hvf-init.cpio", "tools/runner/start.sh",
            "tools/runner/bin/job", "tools/runner/bin/containerd",
            "tools/runner/bin/containerd-shim-runc-v2", "tools/runner/bin/buildkitd",
            "tools/crun-1.31-arm64", "tools/runner/emulators/qemu-x86_64",
            "tools/e2fsprogs/e2fsck", "tools/e2fsprogs/resize2fs",
        ] {
            XCTAssertNotNil(manifest.digests[expectedKey], "missing digest for \(expectedKey)")
        }

        let stagedDir = URL(fileURLWithPath: try XCTUnwrap(HVFPayloadStore.status(layout: layout).stagedPath))
        try HVFPayloadStore.verify(payloadDirectory: stagedDir)

        // Tamper containerd inside the committed version -> verify refuses it.
        HVFPayloadStore.setReadOnly(stagedDir, false)
        try Data("tampered-containerd".utf8).write(
            to: stagedDir.appendingPathComponent("tools/runner/bin/containerd"))
        XCTAssertThrowsError(try HVFPayloadStore.verify(payloadDirectory: stagedDir)) { error in
            XCTAssertTrue(error.localizedDescription.contains("tools/runner/bin/containerd"), "\(error)")
        }
    }

    func testVerifyReleaseManifestIfPresentAcceptsValidAndRefusesTampered() throws {
        let app = try fullAppBundle(tag: "signed")
        let macOS = app.appendingPathComponent("Contents/MacOS")
        let res = app.appendingPathComponent("Contents/Resources")
        let tools = res.appendingPathComponent("micropod-oci-tools")

        var hvfFiles: [String: String] = [
            "micropod-vmm": try UpdateServiceWitness.digest(macOS.appendingPathComponent("micropod-vmm")),
            "vmlinux-hvf": try UpdateServiceWitness.digest(res.appendingPathComponent("vmlinux-hvf")),
            "mp-hvf-init.cpio": try UpdateServiceWitness.digest(res.appendingPathComponent("mp-hvf-init.cpio")),
            "micropod-oci-tools/runner/start.sh": try UpdateServiceWitness.digest(
                tools.appendingPathComponent("runner/start.sh")),
        ]
        for rel in HVFPayloadStore.hashedToolRelativePaths {
            hvfFiles["micropod-oci-tools/\(rel)"] = try UpdateServiceWitness.digest(
                tools.appendingPathComponent(rel))
        }
        let manifest = ReleaseManifest(
            version: "0.15.0",
            sourceRevision: String(repeating: "c", count: 40),
            publishedAt: "2026-12-01T00:00:00Z",
            minimumUpdateVersion: "0.13.6",
            hvfPayload: .init(files: hvfFiles))
        let key = Curve25519.Signing.PrivateKey()
        let pub = key.publicKey.rawRepresentation.base64EncodedString()
        let manifestBytes = try JSONEncoder().encode(manifest)
        let sigBytes = Data((try key.signature(for: manifestBytes).base64EncodedString() + "\n").utf8)

        let manifestURL = res.appendingPathComponent(ReleaseManifest.fileName)
        let sigURL = res.appendingPathComponent(ReleaseManifest.signatureFileName)
        try manifestBytes.write(to: manifestURL)
        try sigBytes.write(to: sigURL)

        // Valid signed manifest passes.
        try HVFPayloadStore.verifyReleaseManifestIfPresent(in: app, publicKey: pub)

        // Wrong key is refused.
        let wrongPub = Curve25519.Signing.PrivateKey().publicKey.rawRepresentation.base64EncodedString()
        XCTAssertThrowsError(try HVFPayloadStore.verifyReleaseManifestIfPresent(in: app, publicKey: wrongPub))

        // Tampered guest binary is refused even with a valid manifest signature.
        try Data("evil-qemu".utf8).write(to: tools.appendingPathComponent("runner/emulators/qemu-x86_64"))
        XCTAssertThrowsError(try HVFPayloadStore.verifyReleaseManifestIfPresent(in: app, publicKey: pub)) { error in
            XCTAssertTrue(error.localizedDescription.contains("digest mismatch"), "\(error)")
        }

        // Signature without manifest fails closed.
        try FileManager.default.removeItem(at: manifestURL)
        XCTAssertThrowsError(try HVFPayloadStore.verifyReleaseManifestIfPresent(in: app, publicKey: pub))
    }

    func testDeveloperIDTeamVerificationAcceptsAdHocAndPinnedTeamAndRefusesForeignTeam() throws {
        // Ad-hoc build (no Developer ID authority): allowed.
        try HVFMachineInstaller.verifyDeveloperIDTeamIfSigned(
            details: "Executable=/tmp/micropod-vmm\nSignature=adhoc\nTeamIdentifier=not set\n",
            path: "/tmp/micropod-vmm")

        // Developer ID build signed by Micropod's team WFTX6CN23F: allowed.
        try HVFMachineInstaller.verifyDeveloperIDTeamIfSigned(
            details: """
                Executable=/tmp/micropod-vmm
                Authority=Developer ID Application: Skunkworq (WFTX6CN23F)
                TeamIdentifier=WFTX6CN23F
                """,
            path: "/tmp/micropod-vmm")

        // Developer ID build signed by a foreign team: refused.
        XCTAssertThrowsError(
            try HVFMachineInstaller.verifyDeveloperIDTeamIfSigned(
                details: """
                    Executable=/tmp/micropod-vmm
                    Authority=Developer ID Application: Someone Else (AAAAAAAAAA)
                    TeamIdentifier=AAAAAAAAAA
                    """,
                path: "/tmp/micropod-vmm")
        ) { error in
            XCTAssertTrue(error.localizedDescription.contains("WFTX6CN23F"), "\(error)")
        }
    }

    func testBundledZstdBaseDiskDetectionAndDecompression() throws {
        guard let zstd = HVFMachineInstaller.findZstdExecutable() else {
            throw XCTSkip("zstd executable not available on host")
        }
        let dir = sources.appendingPathComponent("bundle")
        let res = dir.appendingPathComponent("Contents/Resources")
        try FileManager.default.createDirectory(at: res, withIntermediateDirectories: true)

        var rawExt4 = Data(count: 8192)
        rawExt4[0] = 0x42
        rawExt4[1024 + 0x38] = 0x53
        rawExt4[1024 + 0x39] = 0xEF
        let rawURL = sources.appendingPathComponent("raw.ext4")
        try rawExt4.write(to: rawURL)
        XCTAssertTrue(HVFMachineInstaller.isValidBaseDisk(rawURL))

        let zstURL = res.appendingPathComponent(HVFMachineInstaller.compressedBaseDiskName)
        let proc = Process()
        proc.executableURL = zstd
        proc.arguments = ["-q", "-f", "-o", zstURL.path, rawURL.path]
        try proc.run()
        proc.waitUntilExit()
        XCTAssertEqual(proc.terminationStatus, 0)

        XCTAssertTrue(HVFMachineInstaller.isZstd(zstURL))
        XCTAssertTrue(HVFMachineInstaller.isValidBaseDisk(zstURL))
        XCTAssertEqual(
            HVFMachineInstaller.findBundledBaseDisk(in: res)?.path,
            HVFMachineLayout.canonicalPath(zstURL.path))

        let outDisk = sources.appendingPathComponent("decompressed.ext4")
        try HVFMachineInstaller.decompressZstd(zstURL, to: outDisk, progress: { _ in })
        XCTAssertEqual(try Data(contentsOf: outDisk), rawExt4)
    }
}
