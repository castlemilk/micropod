import MicropodCore
import XCTest

@testable import MicropodCLI

final class RuntimeUpdateCommandsTests: XCTestCase {
    /// The root helper verifies component manifests with the key the feeds
    /// are signed with; the two copies must never drift.
    func testTheComponentManifestKeyIsTheReleaseKey() {
        XCTAssertEqual(MicropodReleaseSigning.publicKey, SelfUpdate.publicKey)
    }

    func testUpdateIsAnOwnerCommandThatTakesNoPath() async throws {
        do {
            try await RuntimeUpdateCommands.run(["/Applications/Other.app"])
            XCTFail("A positional argument was accepted")
        } catch is UsageError {}
    }

    // `--force` is root's: the CLI says so before sending anything (the
    // helper decides from the peer's audit token regardless), and as root
    // only a forced update is sent.
    func testForceNeedsRootAndRootNeedsForce() async throws {
        XCTAssertNil(RuntimeUpdateCommands.privilegeProblem(force: true, euid: 0))
        XCTAssertNil(RuntimeUpdateCommands.privilegeProblem(force: false, euid: 501))
        XCTAssertTrue(RuntimeUpdateCommands.privilegeProblem(force: true, euid: 501)?.contains("sudo") == true)
        XCTAssertTrue(
            RuntimeUpdateCommands.privilegeProblem(force: false, euid: 0)?.contains("runtime's owner") == true)
        guard geteuid() != 0 else { throw XCTSkip("run as a user") }
        do {
            try await RuntimeUpdateCommands.run(["--force", "--detach"])
            XCTFail("--force ran without root")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("needs root"), error.localizedDescription)
        }
        do {
            try await RuntimeUpdateCommands.run(["--force", "--bootstrap"])
            XCTFail("--force with --bootstrap was accepted")
        } catch is UsageError {}
    }

    func testAForcedRequestPrintsOneLineNamingTheOverriddenCheck() {
        let forced = RuntimeComponentUpdateSummary(
            operation: UUID(), phase: "staging", rollback: false, sourceVersion: "0.13.12", targetVersion: "0.13.13",
            runtimeOperation: nil, reason: nil, forced: true,
            forcedOver: "unprotected: launchd's live authority job could not be read")
        let line = try? XCTUnwrap(RuntimeUpdateCommands.forcedLine(forced))
        XCTAssertEqual(line?.contains("\n"), false)
        XCTAssertTrue(
            line?.hasPrefix("FORCED over \"unprotected: launchd's live authority job could not be read\"") == true,
            line ?? "")
        let ordinary = RuntimeComponentUpdateSummary(
            operation: UUID(), phase: "staging", rollback: false, sourceVersion: "0.13.12", targetVersion: "0.13.13",
            runtimeOperation: nil, reason: nil)
        XCTAssertTrue(RuntimeUpdateCommands.forcedLine(ordinary)?.contains("overrode nothing") == true)
        XCTAssertNil(RuntimeUpdateCommands.forcedLine(nil))
    }

    // Requirement 1: install-authority refuses unless it runs as root, and as
    // root refuses an executable on a path another account can change.
    func testInstallAuthorityNeedsRootAndAProtectedLaunchPath() async throws {
        guard geteuid() != 0 else { throw XCTSkip("run as a user") }
        do {
            try await RuntimeAuthorityCommands.run([], need: { .inUse })
            XCTFail("install-authority ran without root")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("root"), error.localizedDescription)
        }
        // Without a dedicated runtime in use, it prints that, and the
        // optional command, and succeeds: nothing is wrong.
        try await RuntimeAuthorityCommands.run([], need: { .absent })
        try await RuntimeAuthorityCommands.run([], need: { .unused })
        let root = try RuntimeAuthorityCommands.realPath(FileManager.default.temporaryDirectory.path)
            .appendingPathComponent("iap-" + UUID().uuidString)
        addTeardownBlock { try? FileManager.default.removeItem(at: root) }
        let bin = root.appendingPathComponent("bin")
        try FileManager.default.createDirectory(at: bin, withIntermediateDirectories: true)
        let cli = bin.appendingPathComponent("micropod")
        try Data("cli".utf8).write(to: cli)
        let owners: Set<uid_t> = [0, getuid()]
        // The temporary directory's own ancestors belong to root or this user.
        XCTAssertNil(RuntimeAuthorityCommands.launchPathProblem(cli, owners: owners))
        XCTAssertEqual(chmod(bin.path, 0o777), 0)
        XCTAssertNotNil(RuntimeAuthorityCommands.launchPathProblem(cli, owners: owners))
        XCTAssertEqual(chmod(bin.path, 0o755), 0)
        // R2: the production rule is root-owned only, so a path the invoking
        // administrator owns (an unpacked download) is refused.
        let refused = RuntimeAuthorityCommands.launchPathProblem(cli)
        XCTAssertEqual(refused, "\(cli.path) is not owned by root")
        // An ACL granting write is refused like a mode bit.
        let acl = Process()
        acl.executableURL = URL(fileURLWithPath: "/bin/chmod")
        acl.arguments = ["+a", "everyone allow write", bin.path]
        try acl.run()
        acl.waitUntilExit()
        XCTAssertEqual(acl.terminationStatus, 0)
        XCTAssertEqual(
            RuntimeAuthorityCommands.launchPathProblem(cli, owners: owners), "\(bin.path) carries an ACL")
        XCTAssertEqual(RuntimeAuthorityCommands.installRoot, "/var/root/micropod-install")
    }

    /// `sh -c <script>`'s standard output.
    private func shell(_ script: String) throws -> (status: Int32, out: String) {
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/bin/sh")
        process.arguments = ["-c", script]
        let pipe = Pipe()
        process.standardOutput = pipe
        try process.run()
        let data = pipe.fileHandleForReading.readDataToEndOfFile()
        process.waitUntilExit()
        return (process.terminationStatus, String(decoding: data, as: UTF8.self))
    }

    /// The refusal names one command, filled in for this Mac: root copies
    /// the CLI into a root-only directory, Apple's codesign checks the copy
    /// against Micropod's Developer ID, and only that copy runs.
    func testInstallAuthorityNamesOneSafeCommandFilledInForThisMac() throws {
        let command = RuntimeAuthorityCommands.safeCommand(
            version: "0.14.4", cli: URL(fileURLWithPath: "/Applications/Micropod.app/Contents/MacOS/micropod-cli"),
            app: URL(fileURLWithPath: "/Applications/Micropod.app"))
        let prefix = "sudo /bin/sh -c "
        XCTAssertTrue(command.hasPrefix(prefix + "'"), command)
        // What root's sh is handed, as the administrator's shell reads it.
        let script = try shell("printf %s " + command.dropFirst(prefix.count)).out
        XCTAssertEqual(try shell("/bin/sh -n -c " + command.dropFirst(prefix.count)).status, 0, "valid sh")
        let steps = script.components(separatedBy: "; ")
        XCTAssertEqual(steps.first, "set -eu")
        XCTAssertEqual(steps[1], "d=\"/var/root/micropod-install/0.14.4\"")
        XCTAssertTrue(
            steps.contains(
                "/usr/bin/ditto --noextattr --noacl \"/Applications/Micropod.app/Contents/MacOS/micropod-cli\" "
                    + "\"$d/micropod\""), script)
        let verify = try XCTUnwrap(steps.first { $0.hasPrefix("/usr/bin/codesign --verify --strict -R=") })
        XCTAssertTrue(verify.contains("certificate leaf[subject.OU] = \\\"WFTX6CN23F\\\""), verify)
        XCTAssertTrue(verify.contains("identifier \\\"com.skunkworq.micropod.cli\\\""), verify)
        XCTAssertEqual(
            steps.last, "exec \"$d/micropod\" runtime install-authority --app \"/Applications/Micropod.app\"")
        // Every program root runs before the verified copy is Apple's.
        for step in steps.dropFirst(2).dropLast() {
            XCTAssertTrue(step.hasPrefix("/usr/bin/") || step.hasPrefix("/bin/") || step.hasPrefix("/usr/sbin/"), step)
        }
        let codesignAt = try XCTUnwrap(steps.firstIndex(of: verify))
        XCTAssertEqual(codesignAt, steps.count - 2, "the copy is verified last, right before it runs")
    }

    func testTheDirectoryRootRecreatesIsAlwaysOnePlainName() {
        for version in ["../..", "", ".hidden", "1.0/../../etc", "a b"] {
            let command = RuntimeAuthorityCommands.safeCommand(
                version: version, cli: URL(fileURLWithPath: "/x/micropod"), app: URL(fileURLWithPath: "/x/M.app"))
            XCTAssertTrue(command.contains("d=\"/var/root/micropod-install/current\""), "\(version): \(command)")
        }
    }

    func testPathsAreQuotedSoTheShellReadsThemBackUnchanged() throws {
        for text in ["/Applications/Micropod.app", "/Users/a b/It's \"here\" $HOME `id` \\x"] {
            XCTAssertEqual(try shell("printf %s " + RuntimeAuthorityCommands.doubleQuoted(text)).out, text)
            XCTAssertEqual(try shell("printf %s " + RuntimeAuthorityCommands.singleQuoted(text)).out, text)
        }
        let odd = RuntimeAuthorityCommands.safeCommand(
            version: "0.14.4", cli: URL(fileURLWithPath: "/Users/a b/It's/micropod"),
            app: URL(fileURLWithPath: "/Users/a b/It's/Micropod.app"))
        let script = try shell("printf %s " + odd.dropFirst("sudo /bin/sh -c ".count)).out
        XCTAssertTrue(script.contains("\"/Users/a b/It's/micropod\" \"$d/micropod\""), script)
    }

    /// A Mac that runs its containers on the Micropod engine is told it does
    /// not need install-authority at all, before the command.
    func testInstallAuthorityTellsAnEngineOnlyMacItDoesNotNeedIt() {
        let cli = URL(fileURLWithPath: "/Applications/Micropod.app/Contents/MacOS/micropod-cli")
        let engineOnly = RuntimeAuthorityCommands.guidance(
            app: nil, executable: cli, version: "0.14.4", environment: ["SUDO_UID": "501"], need: { _ in .absent })
        XCTAssertTrue(engineOnly.hasPrefix(DedicatedRuntimeUse.notNeeded), engineOnly)
        XCTAssertTrue(engineOnly.contains("Only if you want the dedicated Apple runtime"), engineOnly)
        XCTAssertTrue(engineOnly.contains("--app \"/Applications/Micropod.app\""), "the CLI's own app: \(engineOnly)")
        XCTAssertTrue(engineOnly.contains("/var/root/micropod-install/0.14.4"), engineOnly)

        var asked: [uid_t] = []
        let dedicated = RuntimeAuthorityCommands.guidance(
            app: URL(fileURLWithPath: "/Volumes/Micropod/Micropod.app"), executable: cli, version: "0.14.4",
            environment: ["SUDO_UID": "501"],
            need: {
                asked.append($0)
                return .inUse
            })
        XCTAssertEqual(asked, [501], "under sudo, the account sudo ran for")
        XCTAssertFalse(dedicated.contains(DedicatedRuntimeUse.notNeeded))
        XCTAssertTrue(dedicated.hasPrefix("To install the runtime authority"), dedicated)
        XCTAssertTrue(dedicated.contains("--app \"/Volumes/Micropod/Micropod.app\""), dedicated)

        let setup = RuntimeAuthorityCommands.guidance(
            app: nil, executable: cli, version: "0.14.4", needed: true, environment: [:], need: { _ in .absent })
        XCTAssertFalse(setup.contains(DedicatedRuntimeUse.notNeeded), "the dedicated runtime's own setup asks for it")

        let unused = RuntimeAuthorityCommands.guidance(
            app: nil, executable: cli, version: "0.14.4", environment: ["SUDO_UID": "501"], need: { _ in .unused })
        XCTAssertTrue(
            unused.hasPrefix("This is optional on this Mac: the Micropod engine is the default runtime"), unused)
        XCTAssertTrue(unused.contains("Only if you want the dedicated Apple runtime"), unused)
    }

    func testRuntimeUpdateOnAMacWithoutTheDedicatedRuntimeHasNothingToDo() async throws {
        try await RuntimeUpdateCommands.run([], need: { .absent })
        try await RuntimeUpdateCommands.run(["--bootstrap"], need: { .absent })
        XCTAssertTrue(RuntimeUpdateCommands.nothingToUpdate.contains("install-authority is not needed here"))
    }

    func testTheDedicatedRuntimeIsPresentOnlyWhenItIsSetUpForThisAccountOrItsHelperIsThere() throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("dru-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: root) }
        let identity = root.appendingPathComponent("identity.json")
        let plist = root.appendingPathComponent("authority.plist")
        XCTAssertFalse(
            DedicatedRuntimeUse.present(owner: 501, identity: identity, authorityPlist: plist, helperRunning: { false })
        )
        XCTAssertTrue(
            DedicatedRuntimeUse.present(owner: 501, identity: identity, authorityPlist: plist, helperRunning: { true }))
        try Data("<plist/>".utf8).write(to: plist)
        XCTAssertTrue(
            DedicatedRuntimeUse.present(owner: 501, identity: identity, authorityPlist: plist, helperRunning: { false })
        )
        XCTAssertEqual(DedicatedRuntimeUse.invokingUser(environment: ["SUDO_UID": "501"]), 501)
        XCTAssertEqual(DedicatedRuntimeUse.invokingUser(environment: [:]), getuid() == 0 ? nil : getuid())
    }

    func testTheDedicatedRuntimeIsUnusedWhenTheEngineIsTheDefaultAndAppleIsOff() {
        var read: [String: String] = [:]
        XCTAssertEqual(DedicatedRuntimeNeed.current(owner: 501, present: { _ in false }), .absent)
        XCTAssertEqual(
            DedicatedRuntimeNeed.current(
                owner: getuid(), environment: ["MICROPOD_RUNTIMES_CONFIG": "/x/runtimes.json"], present: { _ in true },
                appleEnabled: {
                    read = $0
                    return false
                }), .unused)
        XCTAssertEqual(read["MICROPOD_RUNTIMES_CONFIG"], "/x/runtimes.json")
        XCTAssertEqual(
            DedicatedRuntimeNeed.current(owner: getuid(), present: { _ in true }, appleEnabled: { _ in true }), .inUse)
    }

    func testAnUnreachableHelperIsOptionalOnAMacWithoutTheDedicatedRuntime() {
        let absent = RuntimeHelperUnreachable.description(dedicatedPresent: false)
        XCTAssertTrue(absent.contains("It is optional here and the Micropod engine does not need it"), absent)
        XCTAssertFalse(absent.contains("sudo"), absent)
        XCTAssertTrue(
            RuntimeHelperUnreachable.description(dedicatedPresent: true).contains(
                "`sudo micropod runtime install-authority` installs it"))
    }

    // No one types a hash: --confirm is an optional pin, a prefix of at least
    // 12 hex characters (or the whole CDHash) in any case; anything else is a
    // mismatch that refuses the install.
    func testInstallAuthorityConfirmIsAnOptionalCDHashPin() {
        let cdhash = "0123456789abcdef0123456789abcdef01234567"
        for pin in [
            "0123456789ab", "0123456789AB", " 0123456789abc\n", cdhash, cdhash.uppercased(),
        ] {
            XCTAssertTrue(RuntimeAuthorityCommands.confirmPins(pin, cdhash: cdhash), pin)
        }
        for pin in [
            "", "x", "0123456789a", "123456789abc", "0123456789ax", cdhash + "8", "0123456789ab-",
            "０123456789ab",
        ] {
            XCTAssertFalse(RuntimeAuthorityCommands.confirmPins(pin, cdhash: cdhash), pin)
        }
    }
}
