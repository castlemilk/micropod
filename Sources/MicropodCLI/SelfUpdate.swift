import CryptoKit
import Foundation
import MicropodBuildInfo
import MicropodCore
import MicropodRuntime
import Security

/// Updates a standalone CLI install (one not linked into the app bundle)
/// from the release channel the app's Sparkle updater reads:
/// 1. The appcast names the newest version, its DMG, and the DMG's EdDSA
///    signature.
/// 2. The DMG is checked against Sparkle's public key, the one baked into
///    the app — the channel can't hand out anything the release key didn't
///    sign.
/// 3. `micropod-cli`, `MicropodMCP` and `MicropodAPI` (those installed) are
///    copied out of the signed app inside, and must carry the release's
///    Developer ID signature; the new CLI must report the release version.
/// 4. With an HVF machine installed, the app's HVF payload is staged (never
///    activated: `micropod update hvf apply` boots and verifies it). A
///    release without one, or a failed stage, fails the update.
/// 5. Only then are the installed files replaced, each by a rename, keeping
///    `.bak` copies; if one replacement fails, the ones made are undone and
///    the HVF stage is dropped. A running `micropod` keeps its old image.
enum SelfUpdate {
    static let feedURL = URL(string: "https://castlemilk.github.io/micropod/appcast.xml")!
    static let latestManifestURL = URL(
        string: "https://github.com/castlemilk/micropod/releases/latest/download/release-manifest.json")!
    static let releaseManifestBaseURL = "https://github.com/castlemilk/micropod/releases/download"
    /// The app's `SUPublicEDKey` (shared with `MicropodReleaseSigning.publicKey`).
    static let publicKey = MicropodReleaseSigning.publicKey
    /// Code signing requirement for binaries taken from a release: Developer
    /// ID, micropod's team.
    static let requirement = #"anchor apple generic and certificate leaf[subject.OU] = "WFTX6CN23F""#

    static var defaultRollbackDirectory: URL {
        URL(fileURLWithPath: NSHomeDirectory()).appendingPathComponent(".micropod/cli-rollback")
    }

    struct Release: Equatable {
        let version: ReleaseVersion
        let url: URL
        let signature: Data
        let length: Int
        /// The commit the release was built from (`micropodSourceRevision`),
        /// when the feed declares it. A rig upgrade requires it.
        var sourceRevision: String? = nil
        var minimumUpdateVersion: String? = nil
        var workloadProtocol: Int? = nil
        var sha256: String? = nil
        var isTarball: Bool = false
        var manifest: ReleaseManifest? = nil

        static func == (a: Release, b: Release) -> Bool { a.version == b.version && a.url == b.url }
    }

    struct RollbackEntry: Codable, Equatable {
        let installedPath: String
        let backupName: String
        let mode: UInt16
    }

    struct RollbackRecord: Codable, Equatable {
        static let fileName = "manifest.json"
        let schema: Int
        let previousVersion: String
        let targetVersion: String
        let createdAt: Date
        let entries: [RollbackEntry]
    }

    struct RollbackResult: Equatable {
        let restoredVersion: String
        let fromVersion: String
        let restoredFiles: [String]
        let hvfDetail: String?
    }

    /// The newest release the feed describes.
    static func latest(feed: URL = feedOverride ?? feedURL) async throws -> Release {
        let releases = try await fetchFeedReleases(feed: feed)
        guard let newest = releases.max(by: { $0.version < $1.version }) else {
            throw MicropodError.message("the release feed lists no releases")
        }
        return newest
    }

    static func fetchFeedReleases(feed: URL) async throws -> [Release] {
        let data = try await fetchData(from: feed)
        return try parseFeed(data)
    }

    static func fetchData(from url: URL) async throws -> Data {
        if url.isFileURL {
            return try Data(contentsOf: url)
        }
        var request = URLRequest(url: url)
        request.timeoutInterval = 15
        request.cachePolicy = .reloadIgnoringLocalCacheData
        let (data, response) = try await URLSession.shared.data(for: request)
        guard (response as? HTTPURLResponse)?.statusCode == 200 else {
            throw MicropodError.message(
                "fetching \(url) answered HTTP \((response as? HTTPURLResponse)?.statusCode ?? 0)")
        }
        return data
    }

    /// Fetches and cryptographically verifies a signed `release-manifest.json` + `.sig`.
    static func fetchManifest(from url: URL, publicKey: String = publicKey) async throws -> ReleaseManifest {
        let sigURL = URL(string: url.absoluteString + ".sig") ?? url.appendingPathExtension("sig")
        let manifestData = try await fetchData(from: url)
        let sigData = try await fetchData(from: sigURL)
        return try ReleaseManifest.verified(manifestData, signature: sigData, publicKey: publicKey)
    }

    /// Builds a `Release` from a verified `ReleaseManifest`.
    static func release(from manifest: ReleaseManifest, preferTarball: Bool = false) throws -> Release {
        guard let version = ReleaseVersion(manifest.version) else {
            throw MicropodError.message("invalid version '\(manifest.version)' in release manifest")
        }
        let candidates: [(artifact: ReleaseManifest.Artifact?, isTarball: Bool)] =
            preferTarball
            ? [(manifest.artifacts?.tarball, true), (manifest.artifacts?.dmg, false)]
            : [(manifest.artifacts?.dmg, false), (manifest.artifacts?.tarball, true)]
        guard let chosen = candidates.first(where: { $0.artifact?.url != nil }),
            let artifact = chosen.artifact,
            let urlStr = artifact.url,
            let url = URL(string: urlStr),
            url.scheme == "https" || url.isFileURL
        else {
            throw MicropodError.message(
                "release manifest for \(manifest.version) carries no downloadable DMG or tarball URL")
        }
        let sigData = artifact.edSignature.flatMap { Data(base64Encoded: $0) } ?? Data()
        return Release(
            version: version,
            url: url,
            signature: sigData,
            length: Int(artifact.size),
            sourceRevision: manifest.sourceRevision,
            minimumUpdateVersion: manifest.minimumUpdateVersion,
            workloadProtocol: manifest.protocolVersion,
            sha256: artifact.sha256,
            isTarball: chosen.isTarball,
            manifest: manifest)
    }

    /// Resolves a target release from a signed manifest URL, a pinned version
    /// (trying the signed release manifest first with Sparkle appcast fallback),
    /// or the channel's appcast feed.
    static func resolveRelease(
        feed: URL? = nil,
        manifestURL: URL? = nil,
        version: String? = nil,
        channel: String? = nil,
        environment: [String: String] = ProcessInfo.processInfo.environment,
        savedChannel: () -> String? = RigUpgradeCommands.savedChannel,
        preferTarball: Bool = false,
        publicKey: String = publicKey
    ) async throws -> Release {
        if let manifestURL {
            let manifest = try await fetchManifest(from: manifestURL, publicKey: publicKey)
            return try release(from: manifest, preferTarball: preferTarball)
        }
        if let version {
            guard let target = ReleaseVersion(version) else {
                throw UsageError(message: "invalid --version '\(version)' (expected X.Y.Z)")
            }
            // Prefer the signed release manifest for an explicitly pinned version when no custom feed overrides it.
            if feed == nil, environment["MICROPOD_UPDATE_FEED"] == nil,
                let url = URL(string: "\(releaseManifestBaseURL)/v\(target)/\(ReleaseManifest.fileName)"),
                let manifest = try? await fetchManifest(from: url, publicKey: publicKey)
            {
                return try release(from: manifest, preferTarball: preferTarball)
            }
            let resolvedFeed =
                try feed
                ?? RigUpgradeCommands.feedURL(
                    feed: nil, channel: channel, environment: environment, saved: savedChannel)
            let releases = try await fetchFeedReleases(feed: resolvedFeed)
            guard let match = releases.first(where: { $0.version == target }) else {
                throw MicropodError.message(
                    "Micropod \(target) was not found in release manifest or feed \(resolvedFeed)")
            }
            return match
        }
        let effectiveChannel = channel ?? savedChannel() ?? "stable"
        // For the default stable channel without an explicit feed override, prefer
        // GitHub Releases' Ed25519-signed /releases/latest/download/release-manifest.json
        // before falling back to the Sparkle appcast.
        if feed == nil, environment["MICROPOD_UPDATE_FEED"] == nil, effectiveChannel == "stable",
            let manifest = try? await fetchManifest(from: latestManifestURL, publicKey: publicKey)
        {
            return try release(from: manifest, preferTarball: preferTarball)
        }
        let resolvedFeed =
            try feed
            ?? RigUpgradeCommands.feedURL(
                feed: nil, channel: channel, environment: environment, saved: savedChannel)
        if resolvedFeed.pathExtension == "json" {
            let manifest = try await fetchManifest(from: resolvedFeed, publicKey: publicKey)
            return try release(from: manifest, preferTarball: preferTarball)
        }
        let newest = try await latest(feed: resolvedFeed)
        if feed == nil, environment["MICROPOD_UPDATE_FEED"] == nil,
            let verURL = URL(string: "\(releaseManifestBaseURL)/v\(newest.version)/\(ReleaseManifest.fileName)"),
            let manifest = try? await fetchManifest(from: verURL, publicKey: publicKey)
        {
            return try release(from: manifest, preferTarball: preferTarball)
        }
        return newest
    }

    /// Enforces `UpdaterPolicy` constraints (`minimumUpdateVersion` and
    /// `workloadProtocol`) matching the desktop updater.
    static func checkPolicy(
        _ release: Release,
        currentVersion: String = MicropodBuildInfo.version,
        supportedProtocol: Int = Int(MicropodProtocol.apiVersion)
    ) throws {
        if let minStr = release.minimumUpdateVersion,
            let minimum = ReleaseVersion(minStr),
            let running = ReleaseVersion(currentVersion),
            running < minimum
        {
            throw MicropodError.message(
                "Micropod \(release.version) requires at least \(minimum) before upgrading (this is \(running)); "
                    + "upgrade through \(minimum) first or pass --force")
        }
        if let proto = release.workloadProtocol, proto > supportedProtocol {
            throw MicropodError.message(
                "Micropod \(release.version) requires workload protocol v\(proto), newer than this CLI's "
                    + "v\(supportedProtocol); pass --force to override")
        }
    }

    /// For tests of the feed plumbing only: the signature key can't be
    /// overridden, so another feed can't install anything unsigned.
    static var feedOverride: URL? {
        ProcessInfo.processInfo.environment["MICROPOD_UPDATE_FEED"].flatMap(URL.init(string:))
    }

    /// Sparkle appcast items: version, enclosure url, edSignature, length,
    /// minimumUpdateVersion, micropodSourceRevision, micropodWorkloadProtocol.
    static func parseFeed(_ data: Data) throws -> [Release] {
        let parser = AppcastParser()
        let xml = XMLParser(data: data)
        xml.delegate = parser
        guard xml.parse() else {
            throw MicropodError.message(
                "the release feed isn't valid XML: \(xml.parserError?.localizedDescription ?? "?")")
        }
        return parser.items.compactMap { item in
            guard
                let version = (item["sparkle:shortVersionString"] ?? item["sparkle:version"]).flatMap(
                    ReleaseVersion.init),
                let url = item["url"].flatMap(URL.init(string:)), url.scheme == "https",
                let signature = item["sparkle:edSignature"].flatMap({ Data(base64Encoded: $0) }),
                let length = item["length"].flatMap(Int.init), length > 0
            else { return nil }
            let revision = item["micropodSourceRevision"].flatMap {
                $0.range(of: "^[0-9a-f]{40}$", options: .regularExpression) == nil ? nil : $0
            }
            let minUpdate = item["sparkle:minimumUpdateVersion"].flatMap {
                ReleaseVersion($0) != nil ? $0 : nil
            }
            let protocolVersion = item["micropodWorkloadProtocol"].flatMap(Int.init)
            let sha256 = item["micropodSHA256"].flatMap {
                ($0.count == 64 && $0.allSatisfy { $0.isHexDigit && !$0.isUppercase }) ? $0 : nil
            }
            let isTarball = url.pathExtension == "tgz" || url.path.hasSuffix(".tar.gz")
            return Release(
                version: version, url: url, signature: signature, length: length, sourceRevision: revision,
                minimumUpdateVersion: minUpdate, workloadProtocol: protocolVersion, sha256: sha256,
                isTarball: isTarball)
        }
    }

    /// Whether `signature` is the release key's EdDSA signature of `data`.
    static func verify(_ data: Data, signature: Data, publicKey: String = publicKey) -> Bool {
        MicropodReleaseSigning.verify(data, signature: signature, publicKey: publicKey)
    }

    /// Verifies size, SHA-256 (when pinned) and Ed25519 signature (when present)
    /// for a downloaded release artifact, returning its lowercase SHA-256 hex.
    @discardableResult
    static func verifyDownloadedArtifact(
        _ data: Data, for release: Release, publicKey: String = publicKey
    ) throws -> String {
        guard data.count == release.length else {
            throw MicropodError.message("The download is \(data.count) bytes; the feed says \(release.length)")
        }
        let actualSHA = SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
        if let expectedSHA = release.sha256 {
            guard actualSHA == expectedSHA else {
                throw MicropodError.message(
                    "The download's SHA-256 (\(actualSHA.prefix(12))) does not match the signed manifest "
                        + "(\(expectedSHA.prefix(12))); not installing it")
            }
        }
        if !release.signature.isEmpty {
            guard verify(data, signature: release.signature, publicKey: publicKey) else {
                throw MicropodError.message(
                    "The download's signature does not match the release key; not installing it")
            }
        } else if release.manifest == nil || release.sha256 == nil {
            throw MicropodError.message("The release carries neither an Ed25519 signature nor a signed manifest digest")
        }
        return actualSHA
    }

    /// Extracts `Micropod.app` from either a `.dmg` disk image or a `.tgz`/`.tar.gz` tarball.
    static func extractApp(from artifact: URL, isTarball: Bool, to destination: URL) throws {
        let fm = FileManager.default
        if isTarball {
            let unpack = artifact.deletingLastPathComponent().appendingPathComponent("unpack-\(UUID().uuidString)")
            try fm.createDirectory(at: unpack, withIntermediateDirectories: true)
            defer { try? fm.removeItem(at: unpack) }
            try run("/usr/bin/tar", ["-xzf", artifact.path, "-C", unpack.path])
            let rootApp = unpack.appendingPathComponent("Micropod.app")
            if fm.fileExists(atPath: rootApp.path) {
                try run("/usr/bin/ditto", [rootApp.path, destination.path])
                return
            }
            if let children = try? fm.contentsOfDirectory(at: unpack, includingPropertiesForKeys: nil) {
                for child in children {
                    let nested = child.appendingPathComponent("Micropod.app")
                    if fm.fileExists(atPath: nested.path) {
                        try run("/usr/bin/ditto", [nested.path, destination.path])
                        return
                    }
                }
            }
            throw MicropodError.message("tarball \(artifact.lastPathComponent) does not contain Micropod.app")
        }
        let mount = artifact.deletingLastPathComponent().appendingPathComponent("mount-\(UUID().uuidString)")
        try fm.createDirectory(at: mount, withIntermediateDirectories: true)
        try run(
            "/usr/bin/hdiutil",
            ["attach", "-nobrowse", "-readonly", "-noautoopen", "-quiet", "-mountpoint", mount.path, artifact.path])
        defer {
            _ = try? run("/usr/bin/hdiutil", ["detach", "-quiet", "-force", mount.path])
            try? fm.removeItem(at: mount)
        }
        try run("/usr/bin/ditto", [mount.appendingPathComponent("Micropod.app").path, destination.path])
    }

    /// Whether the binary at `path` is signed to satisfy `requirement`.
    static func hasValidSignature(_ path: URL, requirement text: String = requirement) -> Bool {
        var code: SecStaticCode?
        var requirement: SecRequirement?
        guard SecStaticCodeCreateWithPath(path as CFURL, [], &code) == errSecSuccess, let code,
            SecRequirementCreateWithString(text as CFString, [], &requirement) == errSecSuccess
        else { return false }
        return SecStaticCodeCheckValidity(code, SecCSFlags(rawValue: kSecCSCheckAllArchitectures), requirement)
            == errSecSuccess
    }

    // MARK: Installing

    /// The files a standalone install consists of: the CLI itself, and
    /// every other release binary beside it when present — the MCP server
    /// (`micropod-mcp-bin` behind the install.sh wrapper, or a plain
    /// `micropod-mcp`), the API server (`micropod-api-bin` or `micropod-api`),
    /// the Docker shim (`micropod-docker-shim-bin` or `micropod-docker-shim`)
    /// and the shared-filesystem helper (`micropod-sharedfs`). One release
    /// replaces them together, so none is left on the old one.
    static func installedFiles(cli: URL) -> [(bundled: String, path: URL)] {
        let dir = cli.deletingLastPathComponent()
        var files = [("micropod-cli", cli)]
        for (bundled, names) in [
            ("MicropodMCP", ["micropod-mcp-bin", "micropod-mcp"]),
            ("MicropodAPI", ["micropod-api-bin", "micropod-api"]),
            ("micropod-docker-shim", ["micropod-docker-shim-bin", "micropod-docker-shim"]),
            ("micropod-sharedfs", ["micropod-sharedfs"]),
        ] {
            if let path = names.map(dir.appendingPathComponent).first(where: isMachO) {
                files.append((bundled, path))
            }
        }
        return files
    }

    static func isMachO(_ url: URL) -> Bool {
        guard let handle = try? FileHandle(forReadingFrom: url), let head = try? handle.read(upToCount: 4) else {
            return false
        }
        try? handle.close()
        return [[0xCF, 0xFA, 0xED, 0xFE], [0xCA, 0xFE, 0xBA, 0xBE]].contains(Array(head))
    }

    /// Downloads, verifies and installs `release` over the files at `cli`.
    static func install(_ release: Release, cli: URL, progress: @Sendable (String) -> Void) async throws {
        let files = installedFiles(cli: cli)
        let dir = cli.deletingLastPathComponent()
        guard access(dir.path, W_OK) == 0 else {
            throw MicropodError.message("can't write \(dir.path) — run as its owner")
        }
        progress("downloading Micropod \(release.version) (\(ByteFormat.string(Int64(release.length))))…")
        let work = FileManager.default.temporaryDirectory.appendingPathComponent("micropod-update-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: work, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: work) }
        let artifactName = release.isTarball ? "Micropod.tgz" : "Micropod.dmg"
        let download = work.appendingPathComponent(artifactName)
        if release.url.isFileURL {
            try FileManager.default.copyItem(at: release.url, to: download)
        } else {
            let (tempFile, response) = try await URLSession.shared.download(from: release.url)
            defer { try? FileManager.default.removeItem(at: tempFile) }
            guard (response as? HTTPURLResponse)?.statusCode == 200 else {
                throw MicropodError.message("download failed: HTTP \((response as? HTTPURLResponse)?.statusCode ?? 0)")
            }
            try FileManager.default.moveItem(at: tempFile, to: download)
        }
        let data = try Data(contentsOf: download, options: .alwaysMapped)
        _ = try verifyDownloadedArtifact(data, for: release)
        progress("signature verified; unpacking")

        let extractedApp = work.appendingPathComponent("Micropod.app")
        try extractApp(from: download, isTarball: release.isTarball, to: extractedApp)
        try installRelease(
            from: extractedApp, version: release.version,
            revision: release.sourceRevision, files: files, hvf: HVFMachineLayout(), progress: progress)
    }

    /// How `installRelease` checks what it takes from a release; replaced in tests.
    struct ReleaseChecks: Sendable {
        /// The binary carries the release's Developer ID signature.
        var signedByRelease: @Sendable (URL) -> Bool
        /// What `<cli> version` prints.
        var reportedVersion: @Sendable (URL) throws -> String
        /// Require the hypervisor entitlement on the staged micropod-vmm.
        var hvfEntitlement: Bool

        static let live = ReleaseChecks(
            signedByRelease: { SelfUpdate.hasValidSignature($0) },
            reportedVersion: { try SelfUpdate.output($0.path, ["version"]) }, hvfEntitlement: true)
    }

    /// Whether `layout` holds an HVF machine whose payload this update must keep in step.
    static func hvfInstalled(_ layout: HVFMachineLayout) -> Bool {
        layout.resolvePayload().hasBootAssets || HVFPayloadStore.status(layout: layout).staged != nil
    }

    /// Replaces `files` from the app bundle `app` and stages its HVF payload
    /// into `hvf` (when an HVF machine is installed there), all or nothing:
    /// every binary is copied beside its target and checked, and the HVF
    /// payload staged, before anything installed is replaced.
    ///
    /// Previous binaries are saved into `rollbackDirectory` (for `--rollback`)
    /// and temporary `.bak` files beside the binaries are cleaned up on success
    /// when `cleanBackups` is true.
    static func installRelease(
        from app: URL, version: ReleaseVersion, revision: String?, files: [(bundled: String, path: URL)],
        hvf: HVFMachineLayout?, checks: ReleaseChecks = .live,
        cleanBackups: Bool = true,
        rollbackDirectory: URL? = defaultRollbackDirectory,
        previousVersion: String = MicropodBuildInfo.version,
        progress: @Sendable (String) -> Void
    ) throws {
        let fm = FileManager.default
        let macOS = app.appendingPathComponent("Contents/MacOS")
        var staged: [(from: URL, to: URL)] = []
        defer { for item in staged { try? fm.removeItem(at: item.from) } }
        for (bundled, target) in files {
            let source = macOS.appendingPathComponent(bundled)
            guard fm.isExecutableFile(atPath: source.path) else {
                throw MicropodError.message("Micropod \(version) doesn't carry \(bundled) in its app bundle")
            }
            guard checks.signedByRelease(source) else {
                throw MicropodError.message("\(bundled) in Micropod \(version) isn't signed by micropod's Developer ID")
            }
            // Staged beside the target (same volume), so the swap is a rename.
            let staging = target.deletingLastPathComponent()
                .appendingPathComponent(".\(target.lastPathComponent).update-\(getpid())")
            try? fm.removeItem(at: staging)
            try fm.copyItem(at: source, to: staging)
            staged.append((staging, target))
        }
        if let cli = staged.first {
            let reported = try checks.reportedVersion(cli.from)
            guard reported.contains(version.description) else {
                throw MicropodError.message(
                    "the new micropod reports \"\(reported.trimmingCharacters(in: .whitespacesAndNewlines))\", not \(version)"
                )
            }
        }

        // The HVF payload is staged here; the caller (`update cli`) activates it
        // unless `--no-activate-hvf` is passed.
        var stagedHVF: HVFPayloadManifest?
        if let hvf, hvfInstalled(hvf) {
            do {
                _ = try HVFPayloadStore.resolveAssets(from: .directory(app))
            } catch {
                throw MicropodError.message(
                    "Micropod \(version) carries no HVF runtime payload (\(error.localizedDescription)); not "
                        + "installing it, or this CLI would no longer match the HVF machine under \(hvf.root.path)")
            }
            stagedHVF = try HVFPayloadStore.stage(
                from: .directory(app), version: version.description, revision: revision ?? "unknown", layout: hvf,
                verifySignature: checks.hvfEntitlement, progress: progress)
        }

        // Snapshot previous binaries for `micropod update cli --rollback` before swapping.
        var pendingRollbackDir: URL?
        if let rollbackDirectory {
            let parent = rollbackDirectory.deletingLastPathComponent()
            try fm.createDirectory(at: parent, withIntermediateDirectories: true)
            let tmp = parent.appendingPathComponent(".cli-rollback-\(UUID().uuidString)")
            try fm.createDirectory(at: tmp, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
            var entries: [RollbackEntry] = []
            for (index, item) in staged.enumerated() {
                let backupName = "\(index)-\(item.to.lastPathComponent)"
                let dest = tmp.appendingPathComponent(backupName)
                try fm.copyItem(at: item.to, to: dest)
                let attrs = try? fm.attributesOfItem(atPath: item.to.path)
                let mode = (attrs?[.posixPermissions] as? NSNumber)?.uint16Value ?? 0o755
                entries.append(RollbackEntry(installedPath: item.to.path, backupName: backupName, mode: mode))
            }
            let record = RollbackRecord(
                schema: 1, previousVersion: previousVersion, targetVersion: version.description,
                createdAt: Date(), entries: entries)
            let encoder = JSONEncoder()
            encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
            encoder.dateEncodingStrategy = .iso8601
            try encoder.encode(record).write(to: tmp.appendingPathComponent(RollbackRecord.fileName), options: .atomic)
            pendingRollbackDir = tmp
        }
        defer {
            if let pendingRollbackDir { try? fm.removeItem(at: pendingRollbackDir) }
        }

        // Processes started from a file this replaces keep running the old
        // release in memory; they are named once the swap is done (this one
        // excepted), so none is mistaken for updated.
        let inspector = HVFDarwinProcessInspector()
        let stillOld = staged.map { item in
            (
                name: item.to.lastPathComponent,
                pids: inspector.processes(executable: HVFMachineLayout.canonicalPath(item.to.path))
                    .filter { $0 != getpid() }
            )
        }.filter { !$0.pids.isEmpty }

        var swapped: [(target: URL, backup: URL)] = []
        do {
            for (from, to) in staged {
                let backup = to.appendingPathExtension("bak")
                try? fm.removeItem(at: backup)
                try fm.copyItem(at: to, to: backup)
                _ = chflags(backup.path, 0)
                guard rename(from.path, to.path) == 0 else {
                    let message = String(cString: strerror(errno))
                    try? fm.removeItem(at: backup)
                    throw MicropodError.message("replacing \(to.path): \(message)")
                }
                swapped.append((to, backup))
            }
        } catch {
            // Back to the old set: never some binaries of each release.
            for item in swapped.reversed() where rename(item.backup.path, item.target.path) != 0 {
                progress("WARNING: could not restore \(item.target.path) from \(item.backup.path)")
            }
            if let hvf, let stagedHVF { try? HVFPayloadStore.unstage(layout: hvf, manifest: stagedHVF) }
            throw error
        }
        staged.removeAll()

        // Commit rollback snapshot and remove stray .bak files from bin/.
        if let rollbackDirectory, let tmp = pendingRollbackDir {
            if fm.fileExists(atPath: rollbackDirectory.path) {
                try? fm.removeItem(at: rollbackDirectory)
            }
            if (try? fm.moveItem(at: tmp, to: rollbackDirectory)) != nil {
                pendingRollbackDir = nil
            }
        }
        if cleanBackups {
            for item in swapped {
                try? fm.removeItem(at: item.backup)
            }
        }

        for process in stillOld {
            progress(
                "restart \(process.name) (pid \(process.pids.map(String.init).joined(separator: ", "))): it still runs "
                    + "the release it started with")
        }

        guard let hvf, let stagedHVF else { return }
        do {
            let removed = try HVFPayloadStore.pruneVersions(layout: hvf, keep: 2)
            if !removed.isEmpty { progress("pruned old HVF payloads: \(removed.joined(separator: ", "))") }
        } catch {
            progress("note: old HVF payloads were not pruned: \(error.localizedDescription)")
        }
        progress("staged HVF runtime payload \(stagedHVF.version)")
    }

    /// Restores standalone CLI/MCP/API binaries from the last saved rollback
    /// snapshot and rolls back the HVF payload when installed.
    static func rollback(
        rollbackDirectory: URL = defaultRollbackDirectory,
        hvf: HVFMachineLayout? = HVFMachineLayout(),
        forceHVF: Bool = false,
        hvfEnvironment: HVFUpdateEnvironment? = nil,
        progress: @escaping @Sendable (String) -> Void = { _ in }
    ) async throws -> RollbackResult {
        let fm = FileManager.default
        let manifestURL = rollbackDirectory.appendingPathComponent(RollbackRecord.fileName)
        guard fm.fileExists(atPath: manifestURL.path) else {
            throw MicropodError.message(
                "no standalone CLI rollback snapshot found at \(rollbackDirectory.path)")
        }
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        let record = try decoder.decode(RollbackRecord.self, from: Data(contentsOf: manifestURL))
        guard record.schema == 1, !record.entries.isEmpty else {
            throw MicropodError.message("rollback snapshot at \(rollbackDirectory.path) is empty or unsupported")
        }
        var staged: [(from: URL, to: URL, mode: UInt16)] = []
        defer { for item in staged { try? fm.removeItem(at: item.from) } }
        for entry in record.entries {
            let source = rollbackDirectory.appendingPathComponent(entry.backupName)
            guard fm.fileExists(atPath: source.path) else {
                throw MicropodError.message("rollback backup file missing: \(source.path)")
            }
            let target = URL(fileURLWithPath: entry.installedPath)
            let tmp = target.deletingLastPathComponent()
                .appendingPathComponent(".\(target.lastPathComponent).rollback-\(getpid())")
            try? fm.removeItem(at: tmp)
            try fm.copyItem(at: source, to: tmp)
            _ = chmod(tmp.path, mode_t(entry.mode))
            staged.append((tmp, target, entry.mode))
        }
        var restored: [String] = []
        for item in staged {
            guard rename(item.from.path, item.to.path) == 0 else {
                throw MicropodError.message(
                    "restoring \(item.to.path): \(String(cString: strerror(errno)))")
            }
            restored.append(item.to.lastPathComponent)
        }
        staged.removeAll()

        var hvfDetail: String?
        if let hvf, hvfInstalled(hvf) {
            let controller = LiveRigHVFController(
                layout: hvf, environment: hvfEnvironment, progress: progress)
            try await controller.rollback(fromVersion: record.targetVersion, force: forceHVF)
            let st = HVFPayloadStore.status(layout: hvf)
            hvfDetail = "HVF payload active: \(st.current?.version ?? "known-good")"
        }
        return RollbackResult(
            restoredVersion: record.previousVersion, fromVersion: record.targetVersion,
            restoredFiles: restored, hvfDetail: hvfDetail)
    }

    @discardableResult
    static func run(_ path: String, _ arguments: [String]) throws -> String {
        try output(path, arguments)
    }

    static func output(_ path: String, _ arguments: [String]) throws -> String {
        let process = Process()
        process.executableURL = URL(fileURLWithPath: path)
        process.arguments = arguments
        let pipe = Pipe()
        process.standardOutput = pipe
        process.standardError = pipe
        process.standardInput = FileHandle.nullDevice
        try process.run()
        let data = pipe.fileHandleForReading.readDataToEndOfFile()
        process.waitUntilExit()
        let text = String(decoding: data, as: UTF8.self)
        guard process.terminationStatus == 0 else {
            throw MicropodError.message(
                "\(URL(fileURLWithPath: path).lastPathComponent) \(arguments.first ?? ""): \(text.trimmingCharacters(in: .whitespacesAndNewlines))"
            )
        }
        return text
    }
}

/// Collects each `<item>`'s version elements and enclosure attributes.
private final class AppcastParser: NSObject, XMLParserDelegate {
    var items: [[String: String]] = []
    private var current: [String: String]?
    private var text = ""

    func parser(
        _ parser: XMLParser, didStartElement name: String, namespaceURI: String?, qualifiedName: String?,
        attributes: [String: String] = [:]
    ) {
        text = ""
        if name == "item" {
            current = [:]
        } else if name == "enclosure", current != nil {
            for (key, value) in attributes { current?[key] = value }
        }
    }

    func parser(_ parser: XMLParser, foundCharacters string: String) { text += string }

    func parser(_ parser: XMLParser, didEndElement name: String, namespaceURI: String?, qualifiedName: String?) {
        if name == "item", let item = current {
            items.append(item)
            current = nil
        } else if current != nil, name.hasPrefix("sparkle:") {
            current?[name] = text.trimmingCharacters(in: .whitespacesAndNewlines)
        }
    }
}

/// A once-a-day, cached "a newer micropod is out" line after interactive
/// commands. The check itself runs in a detached child (`micropod update
/// --refresh`), so no command ever waits on the network.
enum UpdateNotice {
    static var cacheURL: URL {
        URL(fileURLWithPath: NSHomeDirectory()).appendingPathComponent(".micropod/cli-update-check.json")
    }
    static let interval: TimeInterval = 86400

    struct Cache: Codable {
        var checkedAt: Date
        var latest: String?
    }

    static func load() -> Cache? {
        guard let data = try? Data(contentsOf: cacheURL) else { return nil }
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        return try? decoder.decode(Cache.self, from: data)
    }

    static func save(_ cache: Cache) {
        let encoder = JSONEncoder()
        encoder.dateEncodingStrategy = .iso8601
        guard let data = try? encoder.encode(cache) else { return }
        try? FileManager.default.createDirectory(
            at: cacheURL.deletingLastPathComponent(), withIntermediateDirectories: true)
        try? data.write(to: cacheURL, options: .atomic)
    }

    /// Whether this invocation may print a notice: a person at a terminal,
    /// not a script, CI or a JSON consumer.
    static func applies(json: Bool, environment: [String: String] = ProcessInfo.processInfo.environment) -> Bool {
        !json && isatty(STDERR_FILENO) == 1 && isatty(STDOUT_FILENO) == 1 && environment["CI"] == nil
            && environment["MICROPOD_NO_UPDATE_NOTIFIER"] == nil && ReleaseVersion(MicropodBuildInfo.version) != nil
    }

    /// The notice for `latest` against the running version, if newer.
    static func message(latest: String?, kind: CLIInstall.Kind, current: String = MicropodBuildInfo.version) -> String?
    {
        guard let latest, let newer = ReleaseVersion(latest), let running = ReleaseVersion(current), running < newer
        else {
            return nil
        }
        switch kind {
        case .appManaged:
            return "micropod \(newer) is out (this is \(running)) — it comes with the app's update; "
                + "`micropod update apply` restarts into it once downloaded"
        case .standalone:
            return "micropod \(newer) is out (this is \(running)) — `micropod update cli` installs it"
        case .development:
            return nil
        }
    }

    /// Prints the cached notice, and starts a background refresh when the
    /// cache is a day old.
    static func run(json: Bool) {
        guard applies(json: json) else { return }
        let cache = load()
        if let text = message(latest: cache?.latest, kind: CLIInstall.kind(of: CLIInstall.currentExecutable())) {
            FileHandle.standardError.write(Data("\n\(text)\n".utf8))
        }
        guard (cache.map { Date().timeIntervalSince($0.checkedAt) > interval }) ?? true else { return }
        // Claim the slot first, so a burst of commands spawns one check.
        save(Cache(checkedAt: Date(), latest: cache?.latest))
        let child = Process()
        child.executableURL = CLIInstall.currentExecutable()
        child.arguments = ["update", "--refresh"]
        child.standardInput = FileHandle.nullDevice
        child.standardOutput = FileHandle.nullDevice
        child.standardError = FileHandle.nullDevice
        try? child.run()
    }

    /// `micropod update --refresh`: fetch the feed and cache its newest version.
    static func refresh() async {
        guard let release = try? await SelfUpdate.latest() else { return }
        save(Cache(checkedAt: Date(), latest: release.version.description))
    }
}
