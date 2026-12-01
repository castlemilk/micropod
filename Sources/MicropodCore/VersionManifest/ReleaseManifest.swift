import CryptoKit
import Foundation

/// Signed release manifest (`release-manifest.json` + `release-manifest.json.sig`)
/// describing a complete Micropod release: host binaries, DMG/tarball artifacts,
/// HVF microVM payload files + composite digest, and sandbox assets.
///
/// Uses `MicropodReleaseSigning.publicKey` as the single pinned Ed25519 release key.
public struct ReleaseManifest: Codable, Sendable, Equatable {
    public static let currentSchema = 1
    public static let fileName = "release-manifest.json"
    public static let signatureFileName = "release-manifest.json.sig"
    public static let maximumBytes = 512 * 1024
    public static var publicKey: String { MicropodReleaseSigning.publicKey }

    public struct Artifact: Codable, Sendable, Equatable {
        public let url: String?
        public let sha256: String
        public let size: Int64
        public let edSignature: String?

        public init(url: String? = nil, sha256: String, size: Int64, edSignature: String? = nil) {
            self.url = url
            self.sha256 = sha256
            self.size = size
            self.edSignature = edSignature
        }
    }

    public struct Artifacts: Codable, Sendable, Equatable {
        public let dmg: Artifact?
        public let tarball: Artifact?

        public init(dmg: Artifact? = nil, tarball: Artifact? = nil) {
            self.dmg = dmg
            self.tarball = tarball
        }
    }

    public struct HVFPayloadManifest: Codable, Sendable, Equatable {
        /// SHA-256 over sorted `"<relative-path>=<sha256>\n"` lines of `files`.
        public let digest: String
        /// Relative paths (`micropod-vmm`, `vmlinux-hvf`, `mp-hvf-init.cpio`,
        /// `micropod-oci-tools/...`, optional `hvf-base-disk.ext4[.zst]`) -> lowercase SHA-256.
        public let files: [String: String]

        public init(digest: String, files: [String: String]) {
            self.digest = digest
            self.files = files
        }

        public init(files: [String: String]) {
            self.files = files
            self.digest = ReleaseManifest.computeHVFDigest(files: files)
        }
    }

    public struct SandboxManifest: Codable, Sendable, Equatable {
        public let guestSha256: String?
        public let vminitDigest: String?
        public let vminitDiskSha256: String?

        public init(guestSha256: String? = nil, vminitDigest: String? = nil, vminitDiskSha256: String? = nil) {
            self.guestSha256 = guestSha256
            self.vminitDigest = vminitDigest
            self.vminitDiskSha256 = vminitDiskSha256
        }
    }

    public let schema: Int
    public let version: String
    public let sourceRevision: String
    public let channel: String
    public let publishedAt: String
    public let protocolVersion: Int
    public let minimumUpdateVersion: String
    public let artifacts: Artifacts?
    public let files: [String: String]?
    public let hvfPayload: HVFPayloadManifest?
    public let sandbox: SandboxManifest?

    public init(
        schema: Int = Self.currentSchema,
        version: String,
        sourceRevision: String,
        channel: String = "stable",
        publishedAt: String,
        protocolVersion: Int = Int(MicropodProtocol.apiVersion),
        minimumUpdateVersion: String,
        artifacts: Artifacts? = nil,
        files: [String: String]? = nil,
        hvfPayload: HVFPayloadManifest? = nil,
        sandbox: SandboxManifest? = nil
    ) {
        self.schema = schema
        self.version = version
        self.sourceRevision = sourceRevision
        self.channel = channel
        self.publishedAt = publishedAt
        self.protocolVersion = protocolVersion
        self.minimumUpdateVersion = minimumUpdateVersion
        self.artifacts = artifacts
        self.files = files
        self.hvfPayload = hvfPayload
        self.sandbox = sandbox
    }

    /// Canonical SHA-256 digest of an HVF payload file map: sorted `"<key>=<sha256>\n"` lines.
    public static func computeHVFDigest(files: [String: String]) -> String {
        var hasher = SHA256()
        for key in files.keys.sorted() {
            if let value = files[key] {
                hasher.update(data: Data("\(key)=\(value)\n".utf8))
            }
        }
        return hasher.finalize().map { String(format: "%02x", $0) }.joined()
    }

    /// Verifies an Ed25519 signature over `data` against Micropod's pinned release public key.
    /// Accepts either a raw 64-byte Ed25519 signature or UTF-8 base64 text (whitespace trimmed).
    public static func verifySignature(
        _ data: Data, signature: Data, publicKey: String = MicropodReleaseSigning.publicKey
    ) -> Bool {
        if signature.count == 64, MicropodReleaseSigning.verify(data, signature: signature, publicKey: publicKey) {
            return true
        }
        let text = String(decoding: signature, as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
        guard let decoded = Data(base64Encoded: text) else { return false }
        return MicropodReleaseSigning.verify(data, signature: decoded, publicKey: publicKey)
    }

    /// Decodes and validates a release manifest only after verifying its Ed25519 signature.
    public static func verified(
        _ data: Data, signature: Data, publicKey: String = MicropodReleaseSigning.publicKey
    ) throws -> ReleaseManifest {
        guard data.count <= maximumBytes, signature.count <= 1024 else {
            throw MicropodError.message("failedPrecondition: release manifest exceeds size limit")
        }
        guard verifySignature(data, signature: signature, publicKey: publicKey) else {
            throw MicropodError.message(
                "failedPrecondition: release-manifest.json signature does not match Micropod's release key")
        }
        let manifest = try JSONDecoder().decode(ReleaseManifest.self, from: data)
        try manifest.validate()
        return manifest
    }

    /// Loads and validates an unsigned manifest file (for local inspection).
    public static func load(from url: URL) throws -> ReleaseManifest {
        let data = try Data(contentsOf: url)
        guard data.count <= maximumBytes else {
            throw MicropodError.message("failedPrecondition: release manifest at \(url.path) exceeds size limit")
        }
        let manifest = try JSONDecoder().decode(ReleaseManifest.self, from: data)
        try manifest.validate()
        return manifest
    }

    /// Loads `manifestURL` and verifies its Ed25519 signature in `signatureURL`.
    public static func loadVerified(
        manifestURL: URL, signatureURL: URL, publicKey: String = MicropodReleaseSigning.publicKey
    ) throws -> ReleaseManifest {
        let data: Data
        let signature: Data
        do {
            data = try Data(contentsOf: manifestURL)
        } catch {
            throw MicropodError.message(
                "failedPrecondition: cannot read \(manifestURL.path): \(error.localizedDescription)")
        }
        do {
            signature = try Data(contentsOf: signatureURL)
        } catch {
            throw MicropodError.message(
                "failedPrecondition: cannot read \(signatureURL.path): \(error.localizedDescription)")
        }
        return try verified(data, signature: signature, publicKey: publicKey)
    }

    public func validate() throws {
        func isHex(_ value: String, length: Int) -> Bool {
            value.count == length && value.allSatisfy { $0.isHexDigit && !$0.isUppercase }
        }
        func isSafeRelativePath(_ path: String) -> Bool {
            !path.isEmpty && !path.hasPrefix("/") && !path.split(separator: "/").contains("..")
        }
        guard schema == Self.currentSchema else {
            throw MicropodError.message("failedPrecondition: unsupported release manifest schema \(schema)")
        }
        guard ReleaseVersion(version) != nil else {
            throw MicropodError.message("failedPrecondition: invalid release manifest version '\(version)'")
        }
        guard sourceRevision.range(of: #"^[0-9a-f]{7,40}$"#, options: .regularExpression) != nil else {
            throw MicropodError.message(
                "failedPrecondition: invalid release manifest sourceRevision '\(sourceRevision)'")
        }
        guard !channel.isEmpty else {
            throw MicropodError.message("failedPrecondition: release manifest channel is empty")
        }
        guard protocolVersion >= 1 else {
            throw MicropodError.message(
                "failedPrecondition: invalid release manifest protocolVersion \(protocolVersion)")
        }
        guard ReleaseVersion(minimumUpdateVersion) != nil else {
            throw MicropodError.message(
                "failedPrecondition: invalid release manifest minimumUpdateVersion '\(minimumUpdateVersion)'")
        }
        if let artifacts {
            for (name, artifact) in [("dmg", artifacts.dmg), ("tarball", artifacts.tarball)] {
                guard let artifact else { continue }
                guard isHex(artifact.sha256, length: 64), artifact.size > 0 else {
                    throw MicropodError.message("failedPrecondition: malformed \(name) artifact in release manifest")
                }
                if let urlString = artifact.url {
                    guard let url = URL(string: urlString), url.scheme == "https" || url.isFileURL else {
                        throw MicropodError.message("failedPrecondition: invalid \(name) artifact URL '\(urlString)'")
                    }
                }
            }
        }
        if let files {
            for (path, sha) in files {
                guard isSafeRelativePath(path), isHex(sha, length: 64) else {
                    throw MicropodError.message("failedPrecondition: malformed file digest entry '\(path)'")
                }
            }
        }
        if let hvf = hvfPayload {
            guard isHex(hvf.digest, length: 64) else {
                throw MicropodError.message("failedPrecondition: malformed HVF payload digest")
            }
            for (path, sha) in hvf.files {
                guard isSafeRelativePath(path), isHex(sha, length: 64) else {
                    throw MicropodError.message("failedPrecondition: malformed HVF file digest entry '\(path)'")
                }
            }
            let expected = Self.computeHVFDigest(files: hvf.files)
            guard hvf.digest == expected else {
                throw MicropodError.message(
                    "failedPrecondition: HVF payload digest mismatch (declared \(hvf.digest.prefix(12)), "
                        + "computed \(expected.prefix(12)))")
            }
        }
        if let sandbox {
            if let guest = sandbox.guestSha256, !isHex(guest, length: 64) {
                throw MicropodError.message("failedPrecondition: malformed sandbox guestSha256")
            }
            if let disk = sandbox.vminitDiskSha256, !isHex(disk, length: 64) {
                throw MicropodError.message("failedPrecondition: malformed sandbox vminitDiskSha256")
            }
        }
    }

    /// Verifies every HVF payload file listed in `hvfPayload.files` against a `.app`
    /// bundle or flat payload directory on disk.
    public func verifyHVFFiles(in directory: URL) throws {
        guard let hvf = hvfPayload, !hvf.files.isEmpty else { return }
        let fm = FileManager.default
        let canonical = directory.standardizedFileURL
        let isApp =
            canonical.pathExtension == "app"
            || fm.fileExists(atPath: canonical.appendingPathComponent("Contents/MacOS").path)
        let binDir = isApp ? canonical.appendingPathComponent("Contents/MacOS") : canonical
        let resDir = isApp ? canonical.appendingPathComponent("Contents/Resources") : canonical

        for (rel, expected) in hvf.files.sorted(by: { $0.key < $1.key }) {
            let candidate: URL
            if rel == "micropod-vmm" {
                candidate = binDir.appendingPathComponent(rel)
            } else if rel == "vmlinux-hvf" {
                let primary = resDir.appendingPathComponent("vmlinux-hvf")
                let alt = resDir.appendingPathComponent("Image")
                candidate = fm.fileExists(atPath: primary.path) ? primary : alt
            } else if rel.hasPrefix("micropod-oci-tools/") {
                let primary = resDir.appendingPathComponent(rel)
                let suffix = String(rel.dropFirst("micropod-oci-tools/".count))
                let alt = resDir.appendingPathComponent("tools").appendingPathComponent(suffix)
                candidate = fm.fileExists(atPath: primary.path) ? primary : alt
            } else {
                candidate = resDir.appendingPathComponent(rel)
            }
            guard fm.fileExists(atPath: candidate.path) else {
                throw MicropodError.message(
                    "failedPrecondition: release manifest file missing from \(directory.path): \(rel)")
            }
            let actual = try UpdateServiceWitness.digest(candidate)
            guard actual == expected else {
                throw MicropodError.message(
                    "failedPrecondition: release manifest digest mismatch for \(rel) "
                        + "(want \(expected.prefix(12)), got \(actual.prefix(12)))")
            }
        }
    }
}
