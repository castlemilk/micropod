import Darwin
import Foundation
import XCTest

@testable import MicropodCore

final class DiagnosticRedactorTests: XCTestCase {
    private var root: URL!

    override func setUpWithError() throws {
        root = FileManager.default.temporaryDirectory
            .appendingPathComponent("diag-bundle-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        if let root {
            try? FileManager.default.removeItem(at: root)
        }
    }

    func testRedactsSecretsAcrossURLsHeadersTokensFlagsEnvAndPathsWhilePreservingCorrelation() {
        let fixture = """
            2026-12-13T09:30:00Z req_id=op-7f9a2b1c container=ctr-88a1bc4e exit=137
            pull url=https://alice:super-secret-pass@ghcr.io/org/app:v1
            db=postgres://admin:p@ssw0rd@db.internal:5432/app
            Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signaturePayload1234
            X-Registry-Auth: dXNlcjpwYXNzMTIzNDU2
            Cookie: session_id=very-secret-cookie-value
            cmd: micropod registry login ghcr.io --password=cli-pass-999 --token ghp_1234567890abcdef1234567890abcdef
            env: OPENAI_API_KEY=sk-proj-abc1234567890xyz987654321 AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE GITHUB_TOKEN=github_pat_11AAAAA_0123456789abcdef0123456789
            path: /Users/benebsworth/projects/micropod and /Users/Shared/cache
            -----BEGIN RSA PRIVATE KEY-----
            MIIEowIBAAKCAQEAsecretkeybyteshere
            -----END RSA PRIVATE KEY-----
            """

        let redacted = DiagnosticRedactor.redactText(fixture)

        // All secrets and host usernames must be gone.
        XCTAssertFalse(redacted.contains("super-secret-pass"))
        XCTAssertFalse(redacted.contains("p@ssw0rd"))
        XCTAssertFalse(redacted.contains("eyJhbGciOiJIUzI1NiIs"))
        XCTAssertFalse(redacted.contains("dXNlcjpwYXNzMTIzNDU2"))
        XCTAssertFalse(redacted.contains("very-secret-cookie-value"))
        XCTAssertFalse(redacted.contains("cli-pass-999"))
        XCTAssertFalse(redacted.contains("ghp_1234567890abcdef"))
        XCTAssertFalse(redacted.contains("sk-proj-abc1234567890xyz"))
        XCTAssertFalse(redacted.contains("AKIAIOSFODNN7EXAMPLE"))
        XCTAssertFalse(redacted.contains("github_pat_11AAAAA"))
        XCTAssertFalse(redacted.contains("benebsworth"))
        XCTAssertFalse(redacted.contains("secretkeybyteshere"))

        // Useful correlation and non-sensitive context must survive intact.
        XCTAssertTrue(redacted.contains("2026-12-13T09:30:00Z"))
        XCTAssertTrue(redacted.contains("req_id=op-7f9a2b1c"))
        XCTAssertTrue(redacted.contains("container=ctr-88a1bc4e"))
        XCTAssertTrue(redacted.contains("exit=137"))
        XCTAssertTrue(redacted.contains("ghcr.io/org/app:v1"))
        XCTAssertTrue(redacted.contains("/Users/[REDACTED]/projects/micropod"))
        XCTAssertTrue(redacted.contains("/Users/Shared/cache"))
        XCTAssertTrue(redacted.contains("[REDACTED_PRIVATE_KEY]"))
    }

    func testRedactEnvironmentAndArgumentsPreserveNonSensitiveOperations() {
        let env: [String: String] = [
            "HOME": "/Users/benebsworth",
            "MICROPOD_HVF_ROOT": "/Users/benebsworth/.micropod/hvf",
            "GITHUB_TOKEN": "ghp_secretValue12345678901234567890",
            "CUSTOM_SECRET_KEY": "do-not-leak",
            "DOCKER_HOST": "unix:///Users/benebsworth/.micropod/docker.sock",
            "LOG_LEVEL": "debug",
        ]
        let scrubbedEnv = DiagnosticRedactor.redactEnvironment(env)
        XCTAssertEqual(scrubbedEnv["GITHUB_TOKEN"], DiagnosticRedactor.redactedToken)
        XCTAssertEqual(scrubbedEnv["CUSTOM_SECRET_KEY"], DiagnosticRedactor.redactedToken)
        XCTAssertEqual(scrubbedEnv["HOME"], "/Users/[REDACTED]")
        XCTAssertEqual(scrubbedEnv["DOCKER_HOST"], "unix:///Users/[REDACTED]/.micropod/docker.sock")
        XCTAssertEqual(scrubbedEnv["LOG_LEVEL"], "debug")

        let argv = [
            "micropod", "registry", "login", "ghcr.io",
            "-u", "alice",
            "-p", "my-super-secret",
            "--token=tok-999",
            "--url", "https://alice:hunter2@registry.local/v2",
            "--dir", "/Users/benebsworth/work",
        ]
        let scrubbedArgv = DiagnosticRedactor.redactArguments(argv)
        XCTAssertEqual(scrubbedArgv[0...5], ["micropod", "registry", "login", "ghcr.io", "-u", "alice"])
        XCTAssertEqual(scrubbedArgv[6], "-p")
        XCTAssertEqual(scrubbedArgv[7], DiagnosticRedactor.redactedToken)
        XCTAssertEqual(scrubbedArgv[8], "--token=[REDACTED]")
        XCTAssertEqual(scrubbedArgv[10], "https://[REDACTED]@registry.local/v2")
        XCTAssertEqual(scrubbedArgv[12], "/Users/[REDACTED]/work")
    }

    func testDiagnosticBundleEnforcesAllowlistSymlinkRefusalBoundedTailsAndReadOnlyMetadata() throws {
        let srcDir = root.appendingPathComponent("sources", isDirectory: true)
        try FileManager.default.createDirectory(at: srcDir, withIntermediateDirectories: true)

        // 1. Allowlisted oversized log (> 4 KiB cap) containing a secret near the tail.
        let supervisorLog = srcDir.appendingPathComponent("supervisor.log")
        let prefix = String(repeating: "2026-12-13T09:00:00Z info boot-ok\n", count: 250)
        let tailSecret =
            "2026-12-13T09:31:00Z req_id=corr-42 Authorization: Bearer ghp_99887766554433221100aabbccdd\n"
            + "2026-12-13T09:31:01Z path=/Users/benebsworth/.micropod/hvf/disk.ext4\n"
        try Data((prefix + tailSecret).utf8).write(to: supervisorLog)

        // 2. Non-allowlisted secret file (.env) must never be read or included.
        let dotEnv = srcDir.appendingPathComponent(".env")
        try Data("TOP_SECRET_VALUE=should_never_appear_in_bundle\n".utf8).write(to: dotEnv)

        // 3. Symlink disguised with an allowlisted name (`api.log` -> `.env`) must be refused.
        let sneakySymlink = srcDir.appendingPathComponent("api.log")
        try FileManager.default.createSymbolicLink(at: sneakySymlink, withDestinationURL: dotEnv)

        // 4. Missing allowlisted file is recorded cleanly as missing without throwing.
        let missingLog = srcDir.appendingPathComponent("sharedfs.log")

        let components = [
            DiagnosticComponentIdentity(
                name: "micropod-cli",
                installedVersion: "0.21.0",
                currentVersion: "0.21.0",
                desiredVersion: "0.21.0",
                revision: "abc1234",
                state: ComponentState.running.rawValue),
            DiagnosticComponentIdentity(
                name: "apple-runtime",
                state: ComponentState.stopped.rawValue,
                detail: "stopped at /Users/benebsworth/Library"),
        ]
        let checks = [
            DiagnosticCheckRecord(
                name: "runtime",
                ok: true,
                detail: "running via https://user:secretpass@127.0.0.1:45454")
        ]
        let storageReport = StorageAccountant.reconcile(entries: [
            StorageStoreEntry(
                domain: .namedVolumes,
                owner: "vol:pg",
                format: "ext4-raw",
                path: "/Users/benebsworth/vol.img",
                logicalBytes: 1_048_576,
                allocatedBytes: 65_536),
            StorageStoreEntry(
                domain: .volumeClones,
                owner: "ctr:c1",
                format: "apfs-clone",
                path: "/Users/benebsworth/clone.img",
                logicalBytes: 1_048_576,
                allocatedBytes: 65_536,
                cloneSharedOverlap: true),
        ])

        let bundleDir = root.appendingPathComponent("support-bundle", isDirectory: true)
        let manifest = try DiagnosticBundle.create(
            outputDir: bundleDir,
            correlationID: "diag-test-corr-1",
            components: components,
            checks: checks,
            storageReport: storageReport,
            candidateLogFiles: [supervisorLog, dotEnv, sneakySymlink, missingLog],
            maxLogBytes: 2048)

        // Read-only & no auto-upload assertions.
        XCTAssertTrue(manifest.readOnlyCollection)
        XCTAssertFalse(manifest.uploadedAutomatically)
        XCTAssertEqual(manifest.correlationID, "diag-test-corr-1")

        // Component identity keeps explicit "unknown" rather than empty/guess.
        let appleComp = try XCTUnwrap(manifest.components.first(where: { $0.name == "apple-runtime" }))
        XCTAssertEqual(appleComp.installedVersion, ComponentProbe.unknown)
        XCTAssertEqual(appleComp.currentVersion, ComponentProbe.unknown)
        XCTAssertFalse(appleComp.detail.contains("benebsworth"))

        // Check detail was redacted.
        XCTAssertFalse(manifest.checks[0].detail.contains("secretpass"))

        // Storage accounting preserves non-additive APFS clone separation.
        XCTAssertEqual(manifest.storageReport?.additiveAllocatedBytes, 65_536)
        XCTAssertEqual(manifest.storageReport?.nonAdditiveCloneAllocatedBytes, 65_536)

        // Allowlist, symlink refusal, and bounded tail truncation.
        XCTAssertEqual(manifest.logs.count, 1)
        let logArtifact = manifest.logs[0]
        XCTAssertEqual(logArtifact.filename, "logs/supervisor.log")
        XCTAssertTrue(logArtifact.truncated)
        XCTAssertLessThanOrEqual(logArtifact.retainedBytes, 4096)
        XCTAssertFalse(logArtifact.redactedSourcePath.contains("benebsworth"))
        XCTAssertTrue(manifest.skippedFiles.contains("denied-not-allowlisted:.env"))
        XCTAssertTrue(manifest.skippedFiles.contains("denied-non-regular:api.log"))
        XCTAssertTrue(manifest.skippedFiles.contains("missing:sharedfs.log"))

        // Verify on-disk log tail has secrets redacted and correlation preserved.
        let writtenLog = try String(
            contentsOf: bundleDir.appendingPathComponent(logArtifact.filename), encoding: .utf8)
        XCTAssertTrue(writtenLog.contains("req_id=corr-42"))
        XCTAssertFalse(writtenLog.contains("ghp_99887766554433221100aabbccdd"))
        XCTAssertFalse(writtenLog.contains("benebsworth"))
        XCTAssertFalse(writtenLog.contains("should_never_appear_in_bundle"))

        // Verify restrictive bundle permissions (0700 dir, 0600 manifest).
        var dirStat = Darwin.stat()
        XCTAssertEqual(lstat(bundleDir.path, &dirStat), 0)
        XCTAssertEqual(dirStat.st_mode & 0o777, 0o700)
        var manifestStat = Darwin.stat()
        XCTAssertEqual(
            lstat(bundleDir.appendingPathComponent(DiagnosticBundle.manifestFilename).path, &manifestStat), 0)
        XCTAssertEqual(manifestStat.st_mode & 0o777, 0o600)
    }
}
