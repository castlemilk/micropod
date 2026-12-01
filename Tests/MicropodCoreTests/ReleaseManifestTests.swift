import CryptoKit
import Foundation
import XCTest

@testable import MicropodCore

final class ReleaseManifestTests: XCTestCase {
    private var tmp: URL!

    override func setUpWithError() throws {
        tmp = FileManager.default.temporaryDirectory.appendingPathComponent("release-manifest-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: tmp, withIntermediateDirectories: true)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: tmp)
    }

    func testPinnedReleasePublicKeyMatchesSharedConstant() {
        XCTAssertEqual(ReleaseManifest.publicKey, "nJEL+JijqhfC7zxPlqxifCqBM06A3DGki/JmBFTW/VM=")
        XCTAssertEqual(ReleaseManifest.publicKey, MicropodReleaseSigning.publicKey)
    }

    func testCodableRoundTripAndEd25519Verification() throws {
        let key = Curve25519.Signing.PrivateKey()
        let pub = key.publicKey.rawRepresentation.base64EncodedString()
        let rev = String(repeating: "a", count: 40)
        let hvfFiles = [
            "micropod-vmm": String(repeating: "1", count: 64),
            "vmlinux-hvf": String(repeating: "2", count: 64),
            "mp-hvf-init.cpio": String(repeating: "3", count: 64),
            "micropod-oci-tools/runner/start.sh": String(repeating: "4", count: 64),
        ]
        let manifest = ReleaseManifest(
            version: "0.15.0",
            sourceRevision: rev,
            channel: "stable",
            publishedAt: "2026-12-01T00:00:00Z",
            protocolVersion: 1,
            minimumUpdateVersion: "0.13.6",
            artifacts: .init(
                dmg: .init(
                    url: "https://github.com/castlemilk/micropod/releases/download/v0.15.0/Micropod.dmg",
                    sha256: String(repeating: "b", count: 64),
                    size: 123_456,
                    edSignature: "AAAA"),
                tarball: .init(
                    url: "https://github.com/castlemilk/micropod/releases/download/v0.15.0/Micropod.0.15.0.tgz",
                    sha256: String(repeating: "c", count: 64),
                    size: 98_765,
                    edSignature: "BBBB")),
            files: ["Contents/MacOS/Micropod": String(repeating: "d", count: 64)],
            hvfPayload: .init(files: hvfFiles),
            sandbox: .init(
                guestSha256: String(repeating: "e", count: 64),
                vminitDigest: "sha256:" + String(repeating: "f", count: 64)))

        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        let data = try encoder.encode(manifest)
        let rawSig = try key.signature(for: data)
        let b64Sig = Data((rawSig.base64EncodedString() + "\n").utf8)

        // Accepts both raw 64-byte and base64-encoded signatures.
        XCTAssertEqual(try ReleaseManifest.verified(data, signature: rawSig, publicKey: pub), manifest)
        XCTAssertEqual(try ReleaseManifest.verified(data, signature: b64Sig, publicKey: pub), manifest)

        // Refuses tampered payload bytes.
        var tampered = data
        tampered[10] ^= 0x01
        XCTAssertThrowsError(try ReleaseManifest.verified(tampered, signature: b64Sig, publicKey: pub)) { error in
            XCTAssertTrue(error.localizedDescription.contains("signature"), "\(error)")
        }

        // Refuses signatures from a different key.
        let otherPub = Curve25519.Signing.PrivateKey().publicKey.rawRepresentation.base64EncodedString()
        XCTAssertThrowsError(try ReleaseManifest.verified(data, signature: b64Sig, publicKey: otherPub))

        // Load from disk via loadVerified.
        let manifestURL = tmp.appendingPathComponent(ReleaseManifest.fileName)
        let sigURL = tmp.appendingPathComponent(ReleaseManifest.signatureFileName)
        try data.write(to: manifestURL)
        try b64Sig.write(to: sigURL)
        XCTAssertEqual(
            try ReleaseManifest.loadVerified(manifestURL: manifestURL, signatureURL: sigURL, publicKey: pub),
            manifest)
    }

    func testValidationRejectsMismatchedHVFCompositeDigest() throws {
        let bad = ReleaseManifest(
            version: "0.15.0",
            sourceRevision: String(repeating: "a", count: 40),
            publishedAt: "2026-12-01T00:00:00Z",
            minimumUpdateVersion: "0.13.6",
            hvfPayload: .init(
                digest: String(repeating: "0", count: 64),
                files: ["micropod-vmm": String(repeating: "1", count: 64)]))
        XCTAssertThrowsError(try bad.validate()) { error in
            XCTAssertTrue(error.localizedDescription.contains("HVF payload digest mismatch"), "\(error)")
        }
    }

    func testVerifyHVFFilesChecksAppBundleAndRefusesTampering() throws {
        let fm = FileManager.default
        let app = tmp.appendingPathComponent("Micropod.app")
        let macOS = app.appendingPathComponent("Contents/MacOS")
        let res = app.appendingPathComponent("Contents/Resources")
        let runner = res.appendingPathComponent("micropod-oci-tools/runner/bin")
        try fm.createDirectory(at: macOS, withIntermediateDirectories: true)
        try fm.createDirectory(at: runner, withIntermediateDirectories: true)

        let vmm = macOS.appendingPathComponent("micropod-vmm")
        let kernel = res.appendingPathComponent("vmlinux-hvf")
        let initrd = res.appendingPathComponent("mp-hvf-init.cpio")
        let containerd = runner.appendingPathComponent("containerd")
        try Data("vmm-bytes".utf8).write(to: vmm)
        try Data("kernel-bytes".utf8).write(to: kernel)
        try Data("initrd-bytes".utf8).write(to: initrd)
        try Data("containerd-bytes".utf8).write(to: containerd)

        let files: [String: String] = [
            "micropod-vmm": try UpdateServiceWitness.digest(vmm),
            "vmlinux-hvf": try UpdateServiceWitness.digest(kernel),
            "mp-hvf-init.cpio": try UpdateServiceWitness.digest(initrd),
            "micropod-oci-tools/runner/bin/containerd": try UpdateServiceWitness.digest(containerd),
        ]
        let manifest = ReleaseManifest(
            version: "0.15.0",
            sourceRevision: String(repeating: "b", count: 40),
            publishedAt: "2026-12-01T00:00:00Z",
            minimumUpdateVersion: "0.13.6",
            hvfPayload: .init(files: files))
        try manifest.validate()
        try manifest.verifyHVFFiles(in: app)

        // Tamper containerd -> refused.
        try Data("containerd-evil".utf8).write(to: containerd)
        XCTAssertThrowsError(try manifest.verifyHVFFiles(in: app)) { error in
            XCTAssertTrue(error.localizedDescription.contains("digest mismatch"), "\(error)")
        }

        // Restore containerd, then remove initrd -> refused as missing.
        try Data("containerd-bytes".utf8).write(to: containerd)
        try fm.removeItem(at: initrd)
        XCTAssertThrowsError(try manifest.verifyHVFFiles(in: app)) { error in
            XCTAssertTrue(error.localizedDescription.contains("missing"), "\(error)")
        }
    }
}
