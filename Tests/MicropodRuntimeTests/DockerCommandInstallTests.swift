import Darwin
import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

/// `micropod docker cli install|status|uninstall` in a temporary home: the
/// links to Micropod's own docker command, what is never touched, and the
/// status contract Cuttlefish reads.
final class DockerCommandInstallTests: XCTestCase {
    private var root: URL!
    private var home: URL!
    private var binary: URL!
    private var socket: URL!

    override func setUpWithError() throws {
        root = FileManager.default.temporaryDirectory.appendingPathComponent("mpdc-\(UUID().uuidString.prefix(8))")
        home = root.appendingPathComponent("home")
        let bundle = root.appendingPathComponent("Micropod.app/Contents/MacOS")
        try FileManager.default.createDirectory(at: bundle, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(at: home, withIntermediateDirectories: true)
        binary = bundle.appendingPathComponent("micropod-docker")
        try script("#!/bin/sh\necho 'Docker version 29.0.0+micropod.test, build abc1234'\n", at: binary)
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

    private func command(path: [String] = [], signature: String = "valid", extra: [String: String] = [:])
        -> DockerCommandInstall
    {
        var environment = [
            "HOME": home.path, "MICROPOD_DOCKER_BINARY": binary.path, "PATH": path.joined(separator: ":"),
        ]
        environment.merge(extra) { $1 }
        return DockerCommandInstall(
            environment: environment, engineSocket: socket, current: URL(fileURLWithPath: "/usr/bin/true"),
            signatureCheck: { _ in signature })
    }

    private var micropodBin: URL { home.appendingPathComponent(".micropod/bin") }
    private var localBin: URL { home.appendingPathComponent(".local/bin") }

    private func target(_ url: URL) -> String? { try? FileManager.default.destinationOfSymbolicLink(atPath: url.path) }

    func testInstallLinksDockerAndComposeAndIsIdempotent() throws {
        let first = try command().install()
        for dir in [micropodBin, localBin] {
            for name in ["docker", "docker-compose"] {
                XCTAssertEqual(target(dir.appendingPathComponent(name)), binary.path, "\(dir.path)/\(name)")
            }
        }
        XCTAssertEqual(first.actions.filter { $0.hasSuffix("(linked)") }.count, 4, "\(first.actions)")
        let again = try command().install()
        XCTAssertEqual(again.actions.filter { $0.hasSuffix("(unchanged)") }.count, 4, "\(again.actions)")
        let record = try XCTUnwrap(try command().loadRecord())
        XCTAssertEqual(record.binary, binary.path)
        XCTAssertEqual(record.links.count, 4)
    }

    /// Another program's docker in ~/.local/bin is never replaced; one in
    /// ~/.micropod/bin (Micropod's links only) is refused with nothing
    /// changed.
    func testAnotherDockerIsNeverReplaced() throws {
        try script("#!/bin/sh\necho other\n", at: localBin.appendingPathComponent("docker"))
        let outcome = try command().install()
        XCTAssertNil(target(localBin.appendingPathComponent("docker")), "the file is still a file")
        XCTAssertEqual(
            try String(contentsOf: localBin.appendingPathComponent("docker"), encoding: .utf8),
            "#!/bin/sh\necho other\n")
        XCTAssertTrue(outcome.notes.contains { $0.contains("left \(localBin.path)/docker alone") }, "\(outcome.notes)")
        XCTAssertEqual(target(micropodBin.appendingPathComponent("docker")), binary.path)
        XCTAssertEqual(
            target(localBin.appendingPathComponent("docker-compose")), binary.path, "the free name is linked")

        try FileManager.default.removeItem(at: micropodBin)
        try FileManager.default.createDirectory(at: micropodBin, withIntermediateDirectories: true)
        try FileManager.default.createSymbolicLink(
            atPath: micropodBin.appendingPathComponent("docker").path, withDestinationPath: "/usr/local/bin/docker")
        XCTAssertThrowsError(try command().install()) {
            XCTAssertTrue($0.localizedDescription.contains("holds only Micropod's links"), $0.localizedDescription)
        }
        XCTAssertNil(target(micropodBin.appendingPathComponent("docker-compose")), "a refusal changes nothing")
    }

    /// A link to another Micropod bundle's command is Micropod's: install
    /// and refreshLinks repoint it.
    func testLinksToAnotherBundleAreRepointed() throws {
        _ = try command().install()
        let old = root.appendingPathComponent("Old.app/Contents/MacOS/micropod-docker")
        try script("#!/bin/sh\n", at: old)
        try DockerCommandInstall.swapLink(at: localBin.appendingPathComponent("docker"), to: old)
        var status = command().status()
        XCTAssertEqual(status.links.first { $0.path.hasSuffix(".local/bin/docker") }?.state, .stale)
        XCTAssertFalse(status.modified, "another Micropod's link is stale, not modified")
        XCTAssertEqual(try command().refreshLinks(), [localBin.appendingPathComponent("docker").path])
        XCTAssertEqual(target(localBin.appendingPathComponent("docker")), binary.path)
        status = command().status()
        XCTAssertTrue(status.links.allSatisfy { $0.state == .ours })
    }

    func testUninstallRemovesOnlyMicropodsLinks() throws {
        try script("#!/bin/sh\n", at: localBin.appendingPathComponent("docker"))
        _ = try command().install()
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
        XCTAssertEqual(status.engine, socket.path)
        XCTAssertEqual(status.endpoint, "unix://" + socket.path)
        XCTAssertTrue(status.notes.contains { $0.contains("micropod docker cli install") })

        _ = try command().install()
        // Micropod's first on PATH.
        status = command(path: [localBin.path, micropodBin.path, "/usr/bin"]).status()
        XCTAssertTrue(status.installed)
        XCTAssertEqual(status.path, localBin.appendingPathComponent("docker").path)
        XCTAssertEqual(status.version, "29.0.0+micropod.test")
        XCTAssertTrue(status.winsOnPath)
        XCTAssertNil(status.otherDocker)
        XCTAssertFalse(status.modified)

        // Another docker before it.
        let other = root.appendingPathComponent("usr-local-bin")
        try script("#!/bin/sh\n", at: other.appendingPathComponent("docker"))
        status = command(path: [other.path, micropodBin.path]).status()
        XCTAssertTrue(status.installed)
        XCTAssertFalse(status.winsOnPath)
        XCTAssertEqual(status.otherDocker, other.appendingPathComponent("docker").path)
        XCTAssertEqual(status.path, micropodBin.appendingPathComponent("docker").path)
        XCTAssertTrue(
            status.notes.contains { $0.contains("comes first on PATH") && $0.contains("export PATH=") },
            "\(status.notes)")

        // Neither link directory on PATH: the wrapper path still answers.
        status = command(path: ["/usr/bin"]).status()
        XCTAssertEqual(status.path, micropodBin.appendingPathComponent("docker").path)
        XCTAssertFalse(status.winsOnPath)
        XCTAssertTrue(status.notes.contains { $0.contains("is on PATH") }, "\(status.notes)")

        let json = try JSONSerialization.jsonObject(with: JSONEncoder().encode(status)) as? [String: Any]
        for key in ["installed", "path", "version", "winsOnPath", "otherDocker", "engine", "endpoint", "modified"] {
            XCTAssertNotNil(json?[key], key)
        }
        XCTAssertTrue(json?["otherDocker"] is NSNull, "none is null, not absent")
    }

    func testStatusReportsAModifiedLinkOrBinary() throws {
        _ = try command().install()
        try FileManager.default.removeItem(at: localBin.appendingPathComponent("docker-compose"))
        try script("#!/bin/sh\necho replaced\n", at: localBin.appendingPathComponent("docker-compose"))
        var status = command(path: [localBin.path]).status()
        XCTAssertTrue(status.modified)
        XCTAssertTrue(status.notes.contains { $0.contains("was Micropod's and is now") }, "\(status.notes)")
        _ = try command().install()
        XCTAssertTrue(
            FileManager.default.fileExists(atPath: localBin.appendingPathComponent("docker-compose").path),
            "install leaves a file it did not make (now foreign) alone")

        try FileManager.default.removeItem(at: localBin.appendingPathComponent("docker-compose"))
        _ = try command().install()
        status = command(path: [localBin.path], signature: "invalid").status()
        XCTAssertTrue(status.modified, "a binary whose signature no longer validates")
        XCTAssertTrue(status.notes.contains { $0.contains("code signature is invalid") }, "\(status.notes)")
    }

    func testABinaryThatDoesNotRunIsNotInstalled() throws {
        try script("#!/bin/sh\nexit 3\n", at: binary)
        _ = try command().install()
        let status = command(path: [localBin.path]).status()
        XCTAssertFalse(status.installed)
        XCTAssertNil(status.version)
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
    }

    func testParseVersion() {
        XCTAssertEqual(
            DockerCommandInstall.parseVersion("Docker version 29.0.0+micropod.0.14.7, build abc1234\n"),
            "29.0.0+micropod.0.14.7")
        XCTAssertNil(DockerCommandInstall.parseVersion("usage: docker install|uninstall|status"))
    }

    /// With no docker anywhere, the builder setup and the context wiring
    /// use Micropod's command; MICROPOD_DOCKER_CLI still names theirs.
    func testTheWiringFallsBackToMicropodsCommand() throws {
        let layout = HVFMachineLayout(root: home.appendingPathComponent(".micropod/hvf"))
        let environment = ["HOME": home.path, "PATH": "/nonexistent", "MICROPOD_DOCKER_BINARY": binary.path]
        XCTAssertEqual(HVFBuilderSetup.dockerCLI(environment: environment, layout: layout)?.path, binary.path)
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
