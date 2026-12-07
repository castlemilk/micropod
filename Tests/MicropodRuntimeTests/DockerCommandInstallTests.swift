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
    /// Stands in for `/`, where other engines are looked for: the Mac
    /// running the tests may have Docker Desktop or OrbStack installed.
    private var system: URL!

    override func setUpWithError() throws {
        root = FileManager.default.temporaryDirectory.appendingPathComponent("mpdc-\(UUID().uuidString.prefix(8))")
        home = root.appendingPathComponent("home")
        elsewhere = root.appendingPathComponent("usr-local-bin")
        system = root.appendingPathComponent("system")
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
            signatureCheck: { _ in signature }, searchDirectories: [elsewhere], systemRoot: system)
    }

    private var micropodBin: URL { home.appendingPathComponent(".micropod/bin") }
    private var localBin: URL { home.appendingPathComponent(".local/bin") }

    private func target(_ url: URL) -> String? { try? FileManager.default.destinationOfSymbolicLink(atPath: url.path) }

    /// The stand-in binary serves run, build and compose, as a release does.
    private func servesRunBuildAndCompose() throws {
        try script(
            """
            #!/bin/sh
            case "$1" in
            --version) echo 'Docker version 27.5.1+micropod.test, build abc1234' ;;
            --micropod-serves) echo '["build","compose","context","info","run","version"]' ;;
            esac

            """, at: binary)
    }

    /// The PATH link becomes the default only when the binary serves run,
    /// build and compose; serving run alone (stage 1) is not enough.
    func testThePathLinkIsKeyedOnWhatTheBinaryServes() throws {
        XCTAssertFalse(DockerCommandInstall.linksOnPathByDefault(serves: ["context", "info", "run", "version"]))
        XCTAssertFalse(DockerCommandInstall.linksOnPathByDefault(serves: ["build", "run"]))
        XCTAssertTrue(DockerCommandInstall.linksOnPathByDefault(serves: ["build", "compose", "ps", "run"]))
        XCTAssertFalse(command().linksOnPathByDefault())
        XCTAssertNil(try command().linkByDefault(), "unasked, a build serving less links nothing")
        XCTAssertNil(target(micropodBin.appendingPathComponent("docker")))
        try servesRunBuildAndCompose()
        XCTAssertTrue(command().linksOnPathByDefault())
        _ = try command().install()
        XCTAssertEqual(target(localBin.appendingPathComponent("docker")), binary.path, "on PATH by default now")
    }

    /// End to end, with the real binary: Micropod's docker command, built
    /// from dockercli/, serves run, build and compose (--micropod-serves),
    /// so `install` links `docker` and `docker-compose` into ~/.local/bin
    /// without being asked. (Skipped where no Go toolchain or no dockercli
    /// source is at hand.)
    func testTheRealBinaryIsLinkedOnPathByDefault() throws {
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
        for name in DockerCommandInstall.defaultLinkCapabilities {
            XCTAssertTrue(serves.contains(name), "\(name) in \(serves)")
        }
        XCTAssertTrue(command().linksOnPathByDefault())
        let result = try XCTUnwrap(try command().linkByDefault(), "setup and the app link it unasked")
        for name in ["docker", "docker-compose"] {
            XCTAssertEqual(target(micropodBin.appendingPathComponent(name)), binary.path)
            XCTAssertEqual(target(localBin.appendingPathComponent(name)), binary.path, "\(name) on PATH by default")
        }
        XCTAssertEqual(result.serves, serves)
    }

    /// A build that does not serve run, build and compose: only
    /// ~/.micropod/bin by default; ~/.local/bin only when asked.
    func testABuildServingLessIsOnPathOnlyWhenAsked() throws {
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

    /// Another working docker elsewhere (Homebrew's, Docker Desktop's)
    /// blocks nothing and is never touched; status says what Micropod's
    /// links hide from which caller.
    func testAnotherWorkingDockerElsewhereBlocksNothingAndIsNamed() throws {
        let other = elsewhere.appendingPathComponent("docker")
        try script("#!/bin/sh\necho other\n", at: other)
        let outcome = try command().install()
        XCTAssertEqual(target(micropodBin.appendingPathComponent("docker")), binary.path)
        XCTAssertTrue(outcome.notes.contains { $0.contains("\(other.path) is a working docker") }, "\(outcome.notes)")
        XCTAssertEqual(try String(contentsOf: other, encoding: .utf8), "#!/bin/sh\necho other\n", "never touched")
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
        XCTAssertTrue(
            outcome.notes.contains {
                $0.contains("left \(localBin.path)/docker alone: it is not Micropod's (a file)")
                    && $0.contains("`micropod docker cli install --force` replaces it")
            }, "\(outcome.notes)")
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

    /// The default, with a build that serves run, build and compose, for
    /// each thing ~/.local/bin/docker can be: nothing (linked), Micropod's
    /// link (unchanged), another program's file or link (left alone, named,
    /// with the command that replaces it).
    func testTheDefaultLinksThePathWhereTheNameIsFreeOrMicropods() throws {
        try servesRunBuildAndCompose()
        let docker = localBin.appendingPathComponent("docker")

        // Another program's link there: left alone and named, by `install`
        // and by what runs unasked.
        let desktop = elsewhere.appendingPathComponent("docker")
        try script("#!/bin/sh\necho desktop\n", at: desktop)
        try FileManager.default.createDirectory(at: localBin, withIntermediateDirectories: true)
        try FileManager.default.createSymbolicLink(atPath: docker.path, withDestinationPath: desktop.path)
        let linked = try command().install()
        XCTAssertEqual(target(docker), desktop.path, "another program's link is never replaced unasked")
        XCTAssertTrue(
            linked.notes.contains {
                $0.contains("left \(docker.path) alone: it is not Micropod's (a link to \(desktop.path))")
                    && $0.contains("`micropod docker cli install --force` replaces it")
            }, "\(linked.notes)")
        XCTAssertEqual(target(localBin.appendingPathComponent("docker-compose")), binary.path, "the free name")
        let unasked = try XCTUnwrap(try command().linkByDefault())
        XCTAssertFalse(unasked.actions.contains { $0.hasPrefix(docker.path + " ") }, "\(unasked.actions)")
        XCTAssertEqual(target(docker), desktop.path)

        // Nothing there: linked.
        try FileManager.default.removeItem(at: docker)
        let first = try command().install()
        for name in ["docker", "docker-compose"] {
            XCTAssertEqual(target(micropodBin.appendingPathComponent(name)), binary.path)
            XCTAssertEqual(target(localBin.appendingPathComponent(name)), binary.path, "\(name) on PATH by default")
        }
        XCTAssertEqual(first.actions.filter { $0.hasSuffix("(linked)") }, ["\(docker.path) -> \(binary.path) (linked)"])
        XCTAssertTrue(first.serves.contains("compose"))

        // Micropod's link there: unchanged. --on-path is the default now,
        // accepted all the same.
        let again = try command().install(onPath: true)
        XCTAssertEqual(again.actions.filter { $0.hasSuffix("(unchanged)") }.count, 4, "\(again.actions)")
        XCTAssertEqual(try XCTUnwrap(try command().loadRecord()).links.count, 4)
    }

    /// --force over another program's docker in ~/.local/bin: a link is
    /// repointed (what it pointed at stays), a file is kept as
    /// docker.pre-micropod.bak; a taken backup name or a directory is left
    /// alone. ~/.micropod/bin is never forced.
    func testForceReplacesAnotherProgramsDockerOnPathKeepingAFile() throws {
        try servesRunBuildAndCompose()
        let docker = localBin.appendingPathComponent("docker")
        let backup = localBin.appendingPathComponent("docker.pre-micropod.bak")
        try script("#!/bin/sh\necho mine\n", at: docker)
        let forced = try command().install(force: true)
        XCTAssertEqual(target(docker), binary.path)
        XCTAssertEqual(try String(contentsOf: backup, encoding: .utf8), "#!/bin/sh\necho mine\n", "kept, not lost")
        XCTAssertTrue(
            forced.actions.contains { $0.contains("kept as \(backup.path)") && $0.contains("it was a file") },
            "\(forced.actions)")
        XCTAssertTrue(try XCTUnwrap(try command().loadRecord()).links.contains(docker.path))
        let removed = try command().uninstall()
        XCTAssertTrue(removed.notes.contains { $0.contains("`mv \(backup.path) \(docker.path)`") }, "\(removed.notes)")

        // A link elsewhere: repointed; its target stays where it is.
        let desktop = elsewhere.appendingPathComponent("docker")
        try script("#!/bin/sh\necho desktop\n", at: desktop)
        try FileManager.default.createSymbolicLink(atPath: docker.path, withDestinationPath: desktop.path)
        _ = try command().install(force: true)
        XCTAssertEqual(target(docker), binary.path)
        XCTAssertTrue(FileManager.default.fileExists(atPath: desktop.path))

        // The backup name taken: nothing is lost, so nothing is replaced.
        try FileManager.default.removeItem(at: docker)
        try script("#!/bin/sh\necho second\n", at: docker)
        let taken = try command().install(force: true)
        XCTAssertNil(target(docker))
        XCTAssertEqual(try String(contentsOf: docker, encoding: .utf8), "#!/bin/sh\necho second\n")
        XCTAssertEqual(try String(contentsOf: backup, encoding: .utf8), "#!/bin/sh\necho mine\n")
        XCTAssertTrue(taken.notes.contains { $0.contains("is taken") }, "\(taken.notes)")

        // A directory: never replaced, even forced.
        try FileManager.default.removeItem(at: docker)
        try FileManager.default.createDirectory(at: docker, withIntermediateDirectories: true)
        let directory = try command().install(force: true)
        XCTAssertTrue(directory.notes.contains { $0.contains("(a directory)") }, "\(directory.notes)")
        var isDirectory: ObjCBool = false
        XCTAssertTrue(FileManager.default.fileExists(atPath: docker.path, isDirectory: &isDirectory))
        XCTAssertTrue(isDirectory.boolValue)
    }

    /// `uninstall` is an opt-out that is remembered: what runs unasked
    /// (setup, the app at launch, an update: `linkByDefault`) links nothing
    /// until `install` is run again. A record from before the opt-out
    /// existed is no opt-out.
    func testUninstallIsRememberedUntilInstall() throws {
        try servesRunBuildAndCompose()
        XCTAssertNotNil(try command().linkByDefault())
        XCTAssertEqual(target(localBin.appendingPathComponent("docker")), binary.path)
        XCTAssertFalse(command().optedOut)

        _ = try command().uninstall()
        XCTAssertTrue(command().optedOut)
        XCTAssertNil(try command().linkByDefault(), "setup, the app and updates leave it unlinked")
        XCTAssertNil(target(localBin.appendingPathComponent("docker")))
        XCTAssertNil(target(micropodBin.appendingPathComponent("docker")))
        XCTAssertEqual(try command().refreshLinks(), [])
        let status = command(path: [localBin.path]).status()
        XCTAssertEqual(status.optedOut, true)
        XCTAssertTrue(status.notes.contains { $0.contains("removed on purpose") }, "\(status.notes)")
        let json = try JSONSerialization.jsonObject(with: JSONEncoder().encode(status)) as? [String: Any]
        XCTAssertEqual(json?["optedOut"] as? Bool, true)

        // Explicitly asked again: linked, and the default applies again.
        _ = try command().install()
        XCTAssertFalse(command().optedOut)
        XCTAssertEqual(target(localBin.appendingPathComponent("docker")), binary.path)
        XCTAssertNil(try XCTUnwrap(try command().loadRecord()).removedAt)

        // A record written before the field: no opt-out.
        try Data(
            #"{"binary":"/x/micropod-docker","installedAt":"2026-11-01T00:00:00Z","links":[]}"#.utf8
        ).write(to: command().recordURL)
        XCTAssertFalse(command().optedOut)
        XCTAssertNotNil(try command().linkByDefault())
    }

    /// When a shell with this PATH does not run Micropod's docker though it
    /// is linked, one note names the docker it runs and the one command
    /// that changes it; no profile is edited and no other docker removed.
    func testADockerEarlierOnPathIsNamedWithTheCommandThatChangesIt() throws {
        try servesRunBuildAndCompose()
        // Homebrew's: bin/docker links into its Cellar.
        let brew = root.appendingPathComponent("homebrew")
        let cellar = brew.appendingPathComponent("Cellar/docker/29.1.0/bin/docker")
        try script("#!/bin/sh\necho brew\n", at: cellar)
        try FileManager.default.createDirectory(
            at: brew.appendingPathComponent("bin"), withIntermediateDirectories: true)
        let brewDocker = brew.appendingPathComponent("bin/docker")
        try FileManager.default.createSymbolicLink(
            atPath: brewDocker.path, withDestinationPath: "../Cellar/docker/29.1.0/bin/docker")
        XCTAssertEqual(DockerCommandInstall.homebrewFormula(brewDocker.path), "docker")

        let outcome = try command(path: [brew.appendingPathComponent("bin").path, localBin.path]).install()
        XCTAssertEqual(target(localBin.appendingPathComponent("docker")), binary.path, "linked all the same")
        XCTAssertTrue(
            outcome.notes.contains {
                $0.contains("a shell here runs \(brewDocker.path) (Homebrew's docker)")
                    && $0.contains("`brew uninstall docker` makes `docker` Micropod's")
            }, "\(outcome.notes)")
        XCTAssertTrue(FileManager.default.fileExists(atPath: cellar.path), "never removed")
        var status = command(path: [brew.appendingPathComponent("bin").path, localBin.path]).status()
        XCTAssertFalse(status.winsOnPath)
        XCTAssertEqual(status.otherDocker, brewDocker.path)

        // Another docker first (Docker Desktop's): put ~/.local/bin first.
        let desktop = elsewhere.appendingPathComponent("docker")
        try script("#!/bin/sh\necho desktop\n", at: desktop)
        status = command(path: [elsewhere.path, localBin.path]).status()
        XCTAssertTrue(
            status.notes.contains {
                $0.contains("a shell here runs \(desktop.path), not Micropod's (it comes before \(localBin.path)")
                    && $0.contains(#"`export PATH="$HOME/.local/bin:$PATH"` in your shell profile"#)
            }, "\(status.notes)")

        // ~/.local/bin not on PATH at all, and no docker on it.
        let empty = root.appendingPathComponent("empty")
        try FileManager.default.createDirectory(at: empty, withIntermediateDirectories: true)
        status = command(path: [empty.path]).status()
        let notOnPath = "\(localBin.path) is not on this PATH, so a shell here runs no docker"
        XCTAssertTrue(status.notes.contains { $0.contains(notOnPath) }, "\(status.notes)")

        // Micropod's first: nothing to say about PATH.
        status = command(path: [localBin.path, elsewhere.path]).status()
        XCTAssertTrue(status.winsOnPath)
        XCTAssertFalse(status.notes.contains { $0.contains("a shell here runs") }, "\(status.notes)")
    }

    /// Every engine in the one list is found at each of its install paths,
    /// by presence alone; one with an app bundle is also found by a docker
    /// that resolves into it, wherever that bundle is.
    func testEveryOtherEngineIsFoundWhereItIsInstalled() throws {
        let fm = FileManager.default
        XCTAssertNil(command().otherEngine())
        for engine in DockerCommandInstall.engines {
            XCTAssertFalse(engine.paths.isEmpty, engine.name)
            for path in engine.paths {
                let url =
                    path.hasPrefix("~/")
                    ? home.appendingPathComponent(String(path.dropFirst(2)))
                    : system.appendingPathComponent(String(path.dropFirst()))
                try fm.createDirectory(at: url, withIntermediateDirectories: true)
                XCTAssertEqual(
                    command().otherEngine(), DockerCommandInstall.EngineFound(name: engine.name, path: url.path), path)
                try fm.removeItem(at: url)
            }
            guard let bundle = engine.bundle else { continue }
            let inside = root.appendingPathComponent("vendor/\(bundle)/Contents/Resources/bin/docker")
            try script("#!/bin/sh\n", at: inside)
            let onPath = elsewhere.appendingPathComponent("docker")
            try fm.createSymbolicLink(atPath: onPath.path, withDestinationPath: inside.path)
            XCTAssertEqual(
                command().otherEngine(), DockerCommandInstall.EngineFound(name: engine.name, path: onPath.path), bundle)
            try fm.removeItem(at: onPath)
        }
        XCTAssertEqual(
            Set(DockerCommandInstall.engines.map(\.name)),
            ["Docker Desktop", "OrbStack", "Rancher Desktop", "Colima", "Podman"])
    }

    /// A bare docker client is no engine: Homebrew's formula, a binary
    /// someone dropped in /usr/local/bin, a dangling link left by a removed
    /// Docker Desktop. The default stays in force and links ~/.local/bin;
    /// the note says which docker a shell runs.
    func testABareDockerClientDoesNotBlockTheDefault() throws {
        try servesRunBuildAndCompose()
        let brew = root.appendingPathComponent("homebrew")
        try script("#!/bin/sh\n", at: brew.appendingPathComponent("Cellar/docker/29.1.0/bin/docker"))
        try FileManager.default.createDirectory(
            at: brew.appendingPathComponent("bin"), withIntermediateDirectories: true)
        try FileManager.default.createSymbolicLink(
            atPath: brew.appendingPathComponent("bin/docker").path,
            withDestinationPath: "../Cellar/docker/29.1.0/bin/docker")
        let dropped = elsewhere.appendingPathComponent("docker")
        try script("#!/bin/sh\n", at: dropped)
        let gone = root.appendingPathComponent("vendor/Docker.app/Contents/Resources/bin/docker")
        let dangling = root.appendingPathComponent("old-bin/docker")
        try FileManager.default.createDirectory(
            at: dangling.deletingLastPathComponent(), withIntermediateDirectories: true)
        try FileManager.default.createSymbolicLink(atPath: dangling.path, withDestinationPath: gone.path)
        let path = [brew.appendingPathComponent("bin").path, dangling.deletingLastPathComponent().path, localBin.path]
        XCTAssertNil(command(path: path).otherEngine())

        let linked = try XCTUnwrap(try command(path: path).linkByDefault())
        XCTAssertEqual(target(localBin.appendingPathComponent("docker")), binary.path)
        XCTAssertTrue(linked.notes.contains { $0.contains("`brew uninstall docker`") }, "\(linked.notes)")
        let status = command(path: path).status()
        XCTAssertEqual(status.defaultOnPath, true)
        XCTAssertNil(status.otherEngine)
    }

    /// The default never hides another engine's working docker: with Docker
    /// Desktop installed and ~/.local/bin first on PATH, an app update
    /// (`linkByDefault`) links nothing, and says why once, as a note the
    /// app does not log. Typed, `install` links all the same: a person
    /// asked.
    func testWithDockerDesktopInstalledAnUpdateLinksNothing() throws {
        try servesRunBuildAndCompose()
        let app = system.appendingPathComponent("Applications/Docker.app")
        let desktopDocker = app.appendingPathComponent("Contents/Resources/bin/docker")
        try script("#!/bin/sh\necho desktop\n", at: desktopDocker)
        let usrLocal = elsewhere.appendingPathComponent("docker")
        try FileManager.default.createSymbolicLink(atPath: usrLocal.path, withDestinationPath: desktopDocker.path)
        let path = [localBin.path, elsewhere.path]

        let update = try XCTUnwrap(try command(path: path).linkByDefault())
        XCTAssertEqual(update.actions, [], "nothing linked, so the app and updates log nothing")
        XCTAssertEqual(
            update.notes,
            [
                "Docker Desktop is installed (\(app.path)), so setup, the app and updates leave `docker` on PATH to "
                    + "it: `micropod docker cli install` links Micropod's anyway"
            ])
        for dir in [localBin, micropodBin] {
            for name in ["docker", "docker-compose"] {
                XCTAssertNil(target(dir.appendingPathComponent(name)), "\(dir.path)/\(name)")
            }
        }
        var status = command(path: path).status()
        XCTAssertEqual(status.defaultOnPath, false)
        XCTAssertEqual(status.otherEngine, DockerCommandInstall.EngineFound(name: "Docker Desktop", path: app.path))
        XCTAssertEqual(status.otherDocker, usrLocal.path, "a shell here runs Docker Desktop's")
        XCTAssertTrue(status.notes.contains { $0.hasPrefix("Docker Desktop is installed") }, "\(status.notes)")
        let json = try JSONSerialization.jsonObject(with: JSONEncoder().encode(status)) as? [String: Any]
        XCTAssertEqual(json?["defaultOnPath"] as? Bool, false)
        XCTAssertEqual((json?["otherEngine"] as? [String: Any])?["name"] as? String, "Docker Desktop")

        // Typed by a person: linked, and the hidden docker is named.
        _ = try command(path: path).install()
        XCTAssertEqual(target(localBin.appendingPathComponent("docker")), binary.path)
        status = command(path: path).status()
        XCTAssertTrue(status.winsOnPath)
        XCTAssertEqual(status.shadowedDocker, usrLocal.path)
        XCTAssertFalse(status.notes.contains { $0.hasPrefix("Docker Desktop is installed") }, "\(status.notes)")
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
        let record = try XCTUnwrap(try command().loadRecord(), "the record remembers the opt-out")
        XCTAssertEqual(record.links, [])
        XCTAssertNotNil(record.removedAt)
        XCTAssertTrue(outcome.notes.contains { $0.contains("left \(localBin.path)/docker alone") })
        XCTAssertEqual(try command().uninstall().actions, ["Micropod's docker command was not installed"])
        XCTAssertEqual(try command().loadRecord()?.removedAt, record.removedAt, "the first opt-out's time is kept")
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
        XCTAssertEqual(json?["optedOut"] as? Bool, false)
        XCTAssertEqual(json?["defaultOnPath"] as? Bool, false, "this build does not serve compose")
        XCTAssertTrue(json?["otherEngine"] is NSNull, "none is null, not absent")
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
                searchDirectories: [], systemRoot: system)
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
            XCTAssertNil(try found(signature).linkByDefault())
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
