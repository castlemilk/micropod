import Darwin
import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

/// `micropod docker cli install|status|uninstall` in a temporary home: the
/// links to Micropod's own docker command, what is never touched or hidden,
/// and the status contract Cuttlefish reads.
final class DockerCommandInstallTests: XCTestCase {
    private var root: URL!
    private var home: URL!
    private var binary: URL!
    private var socket: URL!
    /// Stands in for /usr/local/bin, /opt/homebrew/bin and the like.
    private var elsewhere: URL!

    override func setUpWithError() throws {
        root = FileManager.default.temporaryDirectory.appendingPathComponent("mpdc-\(UUID().uuidString.prefix(8))")
        home = root.appendingPathComponent("home")
        elsewhere = root.appendingPathComponent("usr-local-bin")
        let bundle = root.appendingPathComponent("Micropod.app/Contents/MacOS")
        for dir in [bundle, home!, elsewhere!] {
            try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        }
        binary = bundle.appendingPathComponent("micropod-docker")
        try script(
            """
            #!/bin/sh
            case "$1" in
            --version) echo 'Docker version 27.5.1+micropod.test, build abc1234' ;;
            --micropod-serves) echo '["context","info","version"]' ;;
            esac

            """, at: binary)
        socket = home.appendingPathComponent(".micropod/hvf/run/docker.sock")
    }

    override func tearDownWithError() throws {
        if let root { try? FileManager.default.removeItem(at: root) }
    }

    private func script(_ text: String, at url: URL) throws {
        try FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        try Data(text.utf8).write(to: url)
        chmod(url.path, 0o755)
    }

    private func command(path: [String] = [], signature: String = "valid") -> DockerCommandInstall {
        let environment = [
            "HOME": home.path, "MICROPOD_DOCKER_BINARY": binary.path, "PATH": path.joined(separator: ":"),
        ]
        return DockerCommandInstall(
            environment: environment, engineSocket: socket, current: URL(fileURLWithPath: "/usr/bin/true"),
            signatureCheck: { _ in signature }, searchDirectories: [elsewhere])
    }

    private var micropodBin: URL { home.appendingPathComponent(".micropod/bin") }
    private var localBin: URL { home.appendingPathComponent(".local/bin") }

    private func target(_ url: URL) -> String? { try? FileManager.default.destinationOfSymbolicLink(atPath: url.path) }

    /// The PATH link becomes the default only when the binary serves run,
    /// build and compose; serving run alone (stage 1) is not enough.
    func testThePathLinkIsKeyedOnWhatTheBinaryServes() throws {
        XCTAssertFalse(DockerCommandInstall.linksOnPathByDefault(serves: ["context", "info", "run", "version"]))
        XCTAssertFalse(DockerCommandInstall.linksOnPathByDefault(serves: ["build", "run"]))
        XCTAssertTrue(DockerCommandInstall.linksOnPathByDefault(serves: ["build", "compose", "ps", "run"]))
        XCTAssertFalse(command().linksOnPathByDefault())
        try script(
            """
            #!/bin/sh
            case "$1" in
            --version) echo 'Docker version 27.5.1+micropod.test, build abc1234' ;;
            --micropod-serves) echo '["build","compose","context","info","run","version"]' ;;
            esac

            """, at: binary)
        XCTAssertTrue(command().linksOnPathByDefault())
        _ = try command().install()
        XCTAssertEqual(target(localBin.appendingPathComponent("docker")), binary.path, "on PATH by default now")
    }

    /// End to end, with the real binary: Micropod's docker command, built
    /// from dockercli/, says what it serves (--micropod-serves), and
    /// `install` links it onto PATH by default exactly when that holds run,
    /// build and compose: `docker` and `docker-compose` in ~/.local/bin, or
    /// only in ~/.micropod/bin. (Skipped where no Go toolchain or no
    /// dockercli source is at hand.)
    func testTheRealBinaryIsLinkedOnPathByDefaultExactlyWhenItServesRunBuildAndCompose() throws {
        let source = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().appendingPathComponent("dockercli")
        guard FileManager.default.fileExists(atPath: source.appendingPathComponent("go.mod").path) else {
            throw XCTSkip("no dockercli source at \(source.path)")
        }
        let path = (ProcessInfo.processInfo.environment["PATH"] ?? "") + ":/usr/local/go/bin:/opt/homebrew/bin"
        guard
            let go = path.split(separator: ":").map({ URL(fileURLWithPath: String($0)).appendingPathComponent("go") })
                .first(where: { FileManager.default.isExecutableFile(atPath: $0.path) })
        else {
            throw XCTSkip("no Go toolchain on PATH")
        }
        try FileManager.default.removeItem(at: binary)  // setUp's stand-in
        let build = Process()
        build.executableURL = go
        build.arguments = ["build", "-trimpath", "-o", binary.path, "."]
        build.currentDirectoryURL = source
        var env = ProcessInfo.processInfo.environment
        env["CGO_ENABLED"] = "0"
        // Go's own caches are the user's, shared (a test may run with a
        // temporary HOME, which must not fill with Go's module cache).
        if let entry = getpwuid(getuid()), let dir = entry.pointee.pw_dir {
            env["HOME"] = String(cString: dir)
        }
        build.environment = env
        let errors = Pipe()
        build.standardError = errors
        try build.run()
        build.waitUntilExit()
        XCTAssertEqual(
            build.terminationStatus, 0,
            String(decoding: errors.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self))

        let serves = command().serves(binary)
        XCTAssertTrue(serves.contains("run") && serves.contains("build"), "\(serves)")
        let all = DockerCommandInstall.defaultLinkCapabilities.allSatisfy(serves.contains)
        XCTAssertEqual(command().linksOnPathByDefault(), all, "serves \(serves)")
        let result = try command().install()
        for name in ["docker", "docker-compose"] {
            XCTAssertEqual(target(micropodBin.appendingPathComponent(name)), binary.path)
            XCTAssertEqual(
                target(localBin.appendingPathComponent(name)), all ? binary.path : nil,
                "\(name) on PATH by default exactly when run, build and compose are served")
        }
        XCTAssertEqual(result.serves, serves)
    }

    /// By default only ~/.micropod/bin; ~/.local/bin only when asked.
    func testInstallLinksMicropodBinAndThePathOnlyWhenAsked() throws {
        let first = try command().install()
        for name in ["docker", "docker-compose"] {
            XCTAssertEqual(target(micropodBin.appendingPathComponent(name)), binary.path)
            XCTAssertNil(target(localBin.appendingPathComponent(name)), "not on PATH unless asked")
        }
        XCTAssertEqual(first.serves, ["context", "info", "version"])
        XCTAssertEqual(first.actions.filter { $0.hasSuffix("(linked)") }.count, 2, "\(first.actions)")

        let onPath = try command().install(onPath: true)
        XCTAssertEqual(onPath.actions.filter { $0.hasSuffix("(linked)") }.count, 2, "\(onPath.actions)")
        XCTAssertEqual(onPath.actions.filter { $0.hasSuffix("(unchanged)") }.count, 2, "\(onPath.actions)")
        XCTAssertEqual(target(localBin.appendingPathComponent("docker")), binary.path)
        XCTAssertEqual(try XCTUnwrap(try command().loadRecord()).links.count, 4)
        // A later install without --on-path keeps what is there.
        _ = try command().install()
        XCTAssertEqual(try XCTUnwrap(try command().loadRecord()).links.count, 4)
    }

    /// A link must never hide a working docker: refused, naming it, unless
    /// forced; status then says what is hidden.
    func testAnotherWorkingDockerIsNeverHiddenUnlessForced() throws {
        let other = elsewhere.appendingPathComponent("docker")
        try script("#!/bin/sh\necho other\n", at: other)
        XCTAssertThrowsError(try command().install()) {
            let message = $0.localizedDescription
            XCTAssertTrue(message.contains("\(other.path) is a working docker"), message)
            XCTAssertTrue(message.contains("serves only context, info, version"), message)
            XCTAssertTrue(message.contains("--force"), message)
        }
        XCTAssertNil(target(micropodBin.appendingPathComponent("docker")), "a refusal changes nothing")

        let forced = try command().install(force: true)
        XCTAssertTrue(forced.notes.contains { $0.contains("\(other.path) is another working docker") })
        // Micropod's first on PATH: the other one is hidden from this caller.
        var status = command(path: [micropodBin.path, elsewhere.path]).status()
        XCTAssertTrue(status.winsOnPath)
        XCTAssertNil(status.otherDocker)
        XCTAssertEqual(status.shadowedDocker, other.path)
        XCTAssertTrue(status.notes.contains { $0.contains("hides from callers") }, "\(status.notes)")
        // The other one first on PATH: this caller reaches it.
        status = command(path: [elsewhere.path, micropodBin.path]).status()
        XCTAssertFalse(status.winsOnPath)
        XCTAssertEqual(status.otherDocker, other.path)
        XCTAssertNil(status.shadowedDocker)
        // Micropod's not on this PATH at all: the other one is what it hides
        // from a caller (a runner) that lists ~/.micropod/bin first.
        status = command(path: ["/usr/bin"]).status()
        XCTAssertEqual(status.shadowedDocker, other.path)
        // A dangling link to a removed Docker Desktop is no working docker.
        try FileManager.default.removeItem(at: other)
        try FileManager.default.createSymbolicLink(
            atPath: other.path, withDestinationPath: "/Applications/Docker.app/Contents/Resources/bin/docker-gone")
        XCTAssertNil(command(path: [micropodBin.path]).status().shadowedDocker)
    }

    /// Another program's docker in a link directory is never replaced; one in
    /// ~/.micropod/bin (Micropod's links only) is refused with nothing
    /// changed.
    func testAnotherDockerIsNeverReplaced() throws {
        try script("#!/bin/sh\necho other\n", at: localBin.appendingPathComponent("docker"))
        let outcome = try command().install(onPath: true)
        XCTAssertNil(target(localBin.appendingPathComponent("docker")), "the file is still a file")
        XCTAssertEqual(
            try String(contentsOf: localBin.appendingPathComponent("docker"), encoding: .utf8),
            "#!/bin/sh\necho other\n")
        XCTAssertTrue(outcome.notes.contains { $0.contains("left \(localBin.path)/docker alone") }, "\(outcome.notes)")
        XCTAssertEqual(target(micropodBin.appendingPathComponent("docker")), binary.path)
        XCTAssertEqual(
            target(localBin.appendingPathComponent("docker-compose")), binary.path, "the free name is linked")

        // On a Mac where Micropod linked nothing yet (no record), a link
        // someone else put in ~/.micropod/bin is not Micropod's.
        try FileManager.default.removeItem(at: micropodBin)
        try FileManager.default.removeItem(at: command().recordURL)
        try FileManager.default.createDirectory(at: micropodBin, withIntermediateDirectories: true)
        try FileManager.default.createSymbolicLink(
            atPath: micropodBin.appendingPathComponent("docker").path, withDestinationPath: "/usr/local/bin/docker")
        XCTAssertThrowsError(try command().install()) {
            XCTAssertTrue($0.localizedDescription.contains("holds only Micropod's links"), $0.localizedDescription)
        }
        XCTAssertNil(target(micropodBin.appendingPathComponent("docker-compose")), "a refusal changes nothing")
    }

    /// A link to another Micropod.app bundle's command with a valid
    /// signature is stale (Micropod's) and repointed; a link to any other
    /// micropod-docker is modified.
    func testLinksToAnotherBundleAreRepointedAndAnythingElseIsModified() throws {
        _ = try command().install()
        let link = micropodBin.appendingPathComponent("docker")
        let old = root.appendingPathComponent("Old.app/Contents/MacOS/micropod-docker")
        try script("#!/bin/sh\n", at: old)
        try DockerCommandInstall.replaceLink(at: link, to: old)
        var status = command().status()
        XCTAssertEqual(status.links.first { $0.path == link.path }?.state, .stale)
        XCTAssertFalse(status.modified, "another genuine Micropod's link is stale, not modified")
        XCTAssertEqual(try command().refreshLinks(), [link.path])
        XCTAssertEqual(target(link), binary.path)

        // Not a bundle: modified, whatever its name.
        let planted = root.appendingPathComponent("x/micropod-docker")
        try script("#!/bin/sh\n", at: planted)
        try DockerCommandInstall.replaceLink(at: link, to: planted)
        status = command().status()
        XCTAssertEqual(status.links.first { $0.path == link.path }?.state, .modified)
        XCTAssertTrue(status.modified)
        // A bundle whose signature does not validate: modified too.
        try DockerCommandInstall.replaceLink(at: link, to: old)
        XCTAssertEqual(command(signature: "invalid").status().links.first { $0.path == link.path }?.state, .modified)
        // install restores it.
        try DockerCommandInstall.replaceLink(at: link, to: planted)
        let restored = try command().install()
        XCTAssertTrue(restored.actions.contains { $0.contains("(restored;") }, "\(restored.actions)")
        XCTAssertEqual(target(link), binary.path)
    }

    /// A link is created with symlink(2): a file that appeared since the
    /// check is never overwritten; a repoint needs a link there.
    func testLinksNeverOverwriteAFile() throws {
        let path = root.appendingPathComponent("docker")
        try script("#!/bin/sh\n", at: path)
        XCTAssertThrowsError(try DockerCommandInstall.createLink(at: path, to: binary)) {
            XCTAssertTrue(
                $0.localizedDescription.contains("appeared there since it was checked"), $0.localizedDescription)
        }
        XCTAssertThrowsError(try DockerCommandInstall.replaceLink(at: path, to: binary)) {
            XCTAssertTrue($0.localizedDescription.contains("no longer a link"), $0.localizedDescription)
        }
        XCTAssertNil(target(path))
    }

    func testUninstallRemovesOnlyMicropodsLinks() throws {
        try script("#!/bin/sh\n", at: localBin.appendingPathComponent("docker"))
        _ = try command().install(onPath: true)
        let outcome = try command().uninstall()
        XCTAssertTrue(FileManager.default.fileExists(atPath: localBin.appendingPathComponent("docker").path))
        for link in [
            micropodBin.appendingPathComponent("docker"), micropodBin.appendingPathComponent("docker-compose"),
            localBin.appendingPathComponent("docker-compose"),
        ] {
            XCTAssertNil(target(link), link.path)
        }
        XCTAssertFalse(FileManager.default.fileExists(atPath: command().recordURL.path))
        XCTAssertTrue(outcome.notes.contains { $0.contains("left \(localBin.path)/docker alone") })
        XCTAssertEqual(try command().uninstall().actions, ["Micropod's docker command was not installed"])
    }

    /// The fields Cuttlefish reads, under each PATH it may have.
    func testStatusContract() throws {
        var status = command(path: ["/usr/bin", "/bin"]).status()
        XCTAssertFalse(status.installed)
        XCTAssertNil(status.path)
        XCTAssertEqual(status.serves, ["context", "info", "version"])
        XCTAssertEqual(status.engine, socket.path)
        XCTAssertEqual(status.endpoint, "unix://" + socket.path)
        XCTAssertTrue(status.notes.contains { $0.contains("micropod docker cli install") })

        _ = try command().install(onPath: true)
        status = command(path: [localBin.path, micropodBin.path, "/usr/bin"]).status()
        XCTAssertTrue(status.installed)
        XCTAssertEqual(status.path, localBin.appendingPathComponent("docker").path)
        XCTAssertEqual(status.version, "27.5.1+micropod.test")
        XCTAssertTrue(status.winsOnPath)
        XCTAssertNil(status.otherDocker)
        XCTAssertNil(status.shadowedDocker)
        XCTAssertFalse(status.modified)

        // Neither link directory on PATH: the link still answers.
        status = command(path: ["/usr/bin"]).status()
        XCTAssertEqual(status.path, micropodBin.appendingPathComponent("docker").path)
        XCTAssertFalse(status.winsOnPath)

        let json = try JSONSerialization.jsonObject(with: JSONEncoder().encode(status)) as? [String: Any]
        for key in [
            "installed", "path", "version", "winsOnPath", "otherDocker", "shadowedDocker", "engine", "endpoint",
            "modified", "serves",
        ] {
            XCTAssertNotNil(json?[key], key)
        }
        XCTAssertTrue(json?["otherDocker"] is NSNull, "none is null, not absent")
        XCTAssertTrue(json?["shadowedDocker"] is NSNull, "none is null, not absent")
        XCTAssertEqual(json?["serves"] as? [String], ["context", "info", "version"])
    }

    func testStatusReportsAModifiedLinkOrBinary() throws {
        _ = try command().install(onPath: true)
        try FileManager.default.removeItem(at: localBin.appendingPathComponent("docker-compose"))
        try script("#!/bin/sh\necho replaced\n", at: localBin.appendingPathComponent("docker-compose"))
        var status = command(path: [localBin.path]).status()
        XCTAssertTrue(status.modified)
        XCTAssertTrue(status.notes.contains { $0.contains("was Micropod's and is now") }, "\(status.notes)")
        _ = try command().install(onPath: true)
        XCTAssertNil(
            target(localBin.appendingPathComponent("docker-compose")), "install leaves a file it did not make alone")

        try FileManager.default.removeItem(at: localBin.appendingPathComponent("docker-compose"))
        _ = try command().install(onPath: true)
        status = command(path: [localBin.path], signature: "invalid").status()
        XCTAssertTrue(status.modified, "a binary whose signature no longer validates")
        XCTAssertTrue(status.notes.contains { $0.contains("code signature is invalid") }, "\(status.notes)")
    }

    /// A binary found in a user-writable place (here a headless bundle the
    /// running CLI is in) whose signature does not validate is never run:
    /// status reports it modified and serving nothing, install refuses to
    /// link it, and the builder setup does not use it. A valid one is run.
    func testAnUntrustedBinaryIsNeverExecuted() throws {
        let app = root.appendingPathComponent("Planted.app/Contents/MacOS")
        let planted = app.appendingPathComponent("micropod-docker")
        let marker = root.appendingPathComponent("ran")
        try script(
            """
            #!/bin/sh
            /usr/bin/touch '\(marker.path)'
            case "$1" in
            --version) echo 'Docker version 27.5.1+micropod.planted, build 0' ;;
            --micropod-serves) echo '["run","build","compose"]' ;;
            esac

            """, at: planted)
        try script("#!/bin/sh\n", at: app.appendingPathComponent("micropod-cli"))
        func found(_ signature: String) -> DockerCommandInstall {
            DockerCommandInstall(
                environment: ["HOME": home.path, "PATH": micropodBin.path], engineSocket: socket,
                current: app.appendingPathComponent("micropod-cli"), signatureCheck: { _ in signature },
                searchDirectories: [])
        }
        XCTAssertEqual(found("invalid").binary()?.path, planted.path, "the fixture finds the planted binary")

        // Linked earlier (as if by a genuine install), then replaced.
        try FileManager.default.createDirectory(at: micropodBin, withIntermediateDirectories: true)
        try DockerCommandInstall.createLink(at: micropodBin.appendingPathComponent("docker"), to: planted)
        for signature in ["invalid", "wrong team"] {
            let status = found(signature).status()
            XCTAssertEqual(status.signature, signature)
            XCTAssertTrue(status.modified)
            XCTAssertFalse(status.installed)
            XCTAssertEqual(status.serves, [])
            XCTAssertNil(status.version)
            XCTAssertTrue(status.notes.contains { $0.contains("it was not run") }, "\(status.notes)")
            XCTAssertThrowsError(try found(signature).install(force: true)) {
                XCTAssertTrue($0.localizedDescription.contains("neither runs nor links it"), $0.localizedDescription)
            }
            XCTAssertNil(found(signature).trustedBinary())
            XCTAssertEqual(try found(signature).refreshLinks(), [])
        }
        XCTAssertFalse(FileManager.default.fileExists(atPath: marker.path), "the planted binary never ran")

        // The same binary with a valid signature is run.
        let status = found("valid").status()
        XCTAssertEqual(status.serves, ["run", "build", "compose"])
        XCTAssertTrue(FileManager.default.fileExists(atPath: marker.path))
    }

    func testABinaryThatDoesNotRunIsNotInstalled() throws {
        _ = try command().install()
        try script("#!/bin/sh\nexit 3\n", at: binary)
        let status = command(path: [micropodBin.path]).status()
        XCTAssertFalse(status.installed)
        XCTAssertNil(status.version)
        XCTAssertEqual(status.serves, [], "a binary that cannot say serves nothing it can be relied on for")
    }

    /// The real signature check: a copy of a signed system binary is
    /// valid; a byte changed in its code is not.
    func testCodeSignatureCheck() throws {
        let copy = root.appendingPathComponent("true")
        try FileManager.default.copyItem(at: URL(fileURLWithPath: "/usr/bin/true"), to: copy)
        XCTAssertEqual(DockerCommandInstall.signature(copy), "valid")
        var bytes = try Data(contentsOf: copy)
        bytes[0x4000 + 100] ^= 0xff
        try bytes.write(to: copy)
        XCTAssertEqual(DockerCommandInstall.signature(copy), "invalid")
        XCTAssertEqual(DockerCommandInstall.signature(root.appendingPathComponent("absent")), "missing")
    }

    func testBinaryIsFoundInTheBundleByItsStablePath() throws {
        let app = home.appendingPathComponent(".micropod/releases/1.0/Micropod.app")
        try script("#!/bin/sh\n", at: app.appendingPathComponent("Contents/MacOS/micropod-docker"))
        try script("#!/bin/sh\n", at: app.appendingPathComponent("Contents/MacOS/micropod-cli"))
        try FileManager.default.createDirectory(
            at: home.appendingPathComponent(".micropod/current"), withIntermediateDirectories: true)
        try FileManager.default.createSymbolicLink(
            atPath: home.appendingPathComponent(".micropod/current/Micropod.app").path, withDestinationPath: app.path)
        let found = DockerCommandInstall(
            environment: ["HOME": home.path], engineSocket: socket,
            current: app.appendingPathComponent("Contents/MacOS/micropod-cli")
        ).binary()
        XCTAssertEqual(
            found?.path,
            home.appendingPathComponent(".micropod/current/Micropod.app/Contents/MacOS/micropod-docker").path,
            "the stable path, which survives the next update")
        XCTAssertNil(
            DockerCommandInstall(
                environment: ["HOME": home.path, "MICROPOD_DOCKER_BINARY": "/nonexistent"], engineSocket: socket
            ).binary())
        XCTAssertTrue(DockerCommandInstall.isMicropodDocker(binary.path))
        XCTAssertFalse(DockerCommandInstall.isMicropodDocker("/usr/local/bin/docker"))
        XCTAssertTrue(DockerCommandInstall.isBundled(binary))
        XCTAssertFalse(DockerCommandInstall.isBundled(root.appendingPathComponent("x/micropod-docker")))
    }

    func testParseVersion() {
        XCTAssertEqual(
            DockerCommandInstall.parseVersion("Docker version 27.5.1+micropod.0.14.7, build abc1234\n"),
            "27.5.1+micropod.0.14.7")
        XCTAssertNil(DockerCommandInstall.parseVersion("usage: docker install|uninstall|status"))
    }

    /// With no docker anywhere, the builder setup and the context wiring
    /// use Micropod's command by its bundle path, unlinked;
    /// MICROPOD_DOCKER_CLI still names theirs.
    func testTheWiringUsesMicropodsCommandUnlinked() throws {
        let layout = HVFMachineLayout(root: home.appendingPathComponent(".micropod/hvf"))
        let environment = ["HOME": home.path, "PATH": "/nonexistent", "MICROPOD_DOCKER_BINARY": binary.path]
        XCTAssertEqual(HVFBuilderSetup.dockerCLI(environment: environment, layout: layout)?.path, binary.path)
        XCTAssertNil(target(micropodBin.appendingPathComponent("docker")), "nothing is linked")
        var named = environment
        named["MICROPOD_DOCKER_CLI"] = "/bin/sh"
        XCTAssertEqual(HVFBuilderSetup.dockerCLI(environment: named, layout: layout)?.path, "/bin/sh")
        let wiring = HVFDockerWiring(layout: layout, environment: environment)
        XCTAssertTrue(wiring.micropodDocker)
        XCTAssertTrue(
            HVFBuilderSetup.saysNoBuildx(
                HVFCommandResult(
                    status: 1, stderr: "micropod docker: `docker buildx inspect` is not supported yet; Micropod's …")))
    }
}
