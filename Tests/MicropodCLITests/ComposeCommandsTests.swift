import Foundation
import MicropodCore
import MicropodRuntime
import XCTest

@testable import MicropodCLI

/// `micropod compose`: which Compose file a directory gives (Docker
/// Compose's names, in its order), and where a stack runs: the engine
/// `micropod run` would use, so an engine-only Mac runs it on the hvf
/// machine through Micropod's docker compose and never asks Apple's runtime.
final class ComposeCommandsTests: XCTestCase {
    private var root: URL!

    override func setUpWithError() throws {
        root = FileManager.default.temporaryDirectory.appendingPathComponent("compose-cli-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        try? FileManager.default.removeItem(at: root)
    }

    private func directory(_ name: String, files: [String]) throws -> URL {
        let dir = root.appendingPathComponent(name)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        for file in files {
            try Data("services: {}\n".utf8).write(to: dir.appendingPathComponent(file))
        }
        return dir
    }

    private func message(_ error: Error) -> String { errorMessage(error) }

    // MARK: Finding the Compose file

    func testDefaultNamesAreDockerComposesInItsOrder() {
        // compose-go's cli.DefaultFileNames (v2.17.0), which docker compose
        // and dockercli/ load with.
        XCTAssertEqual(
            ComposeCommands.defaultFileNames,
            ["compose.yaml", "compose.yml", "docker-compose.yml", "docker-compose.yaml"])
    }

    func testADirectoryGivesItsFirstComposeFileInDockerComposesOrder() throws {
        let only = try directory("only", files: ["compose.yaml"])
        XCTAssertEqual(try ComposeCommands.resolveSpecPath(only.path).lastPathComponent, "compose.yaml")

        let all = try directory(
            "all", files: ["docker-compose.yaml", "docker-compose.yml", "compose.yml", "compose.yaml"])
        XCTAssertEqual(try ComposeCommands.resolveSpecPath(all.path).lastPathComponent, "compose.yaml")
        XCTAssertEqual(
            ComposeCommands.composeFiles(in: all).map(\.lastPathComponent),
            ["compose.yaml", "compose.yml", "docker-compose.yml", "docker-compose.yaml"])

        let legacy = try directory("legacy", files: ["docker-compose.yaml", "docker-compose.yml"])
        XCTAssertEqual(try ComposeCommands.resolveSpecPath(legacy.path).lastPathComponent, "docker-compose.yml")

        let yml = try directory("yml", files: ["compose.yml", "docker-compose.yml"])
        XCTAssertEqual(try ComposeCommands.resolveSpecPath(yml.path).lastPathComponent, "compose.yml")

        let yaml = try directory("yaml", files: ["docker-compose.yaml"])
        XCTAssertEqual(try ComposeCommands.resolveSpecPath(yaml.path).lastPathComponent, "docker-compose.yaml")
    }

    func testANamedFileIsUsedAsItIs() throws {
        let dir = try directory("named", files: ["stack.yaml", "compose.yaml"])
        let file = dir.appendingPathComponent("stack.yaml")
        XCTAssertEqual(try ComposeCommands.resolveSpecPath(file.path), file)
    }

    func testNoComposeFileNamesWhatWasLookedFor() throws {
        let empty = try directory("empty", files: ["notes.yaml"])
        XCTAssertThrowsError(try ComposeCommands.resolveSpecPath(empty.path)) { error in
            XCTAssertEqual(
                self.message(error),
                "no Compose file in \(empty.path): looked for compose.yaml, compose.yml, docker-compose.yml, "
                    + "docker-compose.yaml")
        }
        let missing = root.appendingPathComponent("nowhere/compose.yaml")
        XCTAssertThrowsError(try ComposeCommands.resolveSpecPath(missing.path)) { error in
            XCTAssertEqual(self.message(error), "no such Compose file or directory: \(missing.path)")
        }
    }

    func testNothingNamedSearchesTheWorkingDirectory() throws {
        let dir = try directory("cwd", files: ["docker-compose.yml", "compose.yaml"])
        let previous = FileManager.default.currentDirectoryPath
        XCTAssertTrue(FileManager.default.changeCurrentDirectoryPath(dir.path))
        defer { FileManager.default.changeCurrentDirectoryPath(previous) }
        XCTAssertEqual(try ComposeCommands.resolveSpecPath(nil).lastPathComponent, "compose.yaml")
    }

    // MARK: Choosing the runtime

    private func registry(config: String?, installed: Bool) throws -> (EngineRegistry, HVFMachineLayout) {
        let configURL = root.appendingPathComponent("runtimes.json")
        if let config { try Data(config.utf8).write(to: configURL) }
        let hvfRoot = root.appendingPathComponent("hvf")
        let layout = HVFMachineLayout(root: hvfRoot)
        if installed {
            let fm = FileManager.default
            try fm.createDirectory(at: layout.tools.appendingPathComponent("runner"), withIntermediateDirectories: true)
            for url in [
                layout.vmm, layout.kernel, layout.initrd, layout.disk,
                layout.tools.appendingPathComponent("runner/start.sh"),
            ] {
                XCTAssertTrue(fm.createFile(atPath: url.path, contents: Data("x".utf8)))
            }
            XCTAssertEqual(chmod(layout.vmm.path, 0o755), 0)
        }
        let environment = [
            "MICROPOD_RUNTIMES_CONFIG": configURL.path, "DOCKER_HOST": "unix:///nonexistent.sock",
            "MICROPOD_HVF_ROOT": hvfRoot.path, "MICROPOD_CI_HOME": "/nonexistent/micropod-ci",
        ]
        let sandbox = SandboxEngine(root: root.appendingPathComponent("sbx"))
        return (EngineRegistry(environment: environment, sandbox: sandbox), layout)
    }

    func testAnEngineOnlyMacRunsComposeOnTheHvfMachine() throws {
        let (registry, layout) = try registry(
            config: #"{"default": "hvf", "engines": {"apple": {"enabled": false}}}"#, installed: true)
        XCTAssertFalse(registry.isEnabled("apple"), "Apple's runtime is off here")
        XCTAssertEqual(
            try ComposeEngine.target(runtime: nil, registry: registry),
            .engine(name: "hvf", endpoint: layout.dockerEndpoint))
        XCTAssertEqual(
            try ComposeEngine.target(runtime: "hvf", registry: registry),
            .engine(name: "hvf", endpoint: layout.dockerEndpoint))
        // Asking for Apple's runtime says it is opt-in, as `micropod run
        // --runtime apple` does: never an XPC error from a runtime that is off.
        XCTAssertThrowsError(try ComposeEngine.target(runtime: "apple", registry: registry)) { error in
            XCTAssertEqual(error as? MicropodError, RuntimeRouter.appleOptIn)
        }
    }

    func testTheDefaultEngineWinsWhileApplesRuntimeIsEnabledToo() throws {
        let (registry, layout) = try registry(config: #"{"default": "hvf"}"#, installed: true)
        XCTAssertTrue(registry.isEnabled("apple"), "an existing install keeps Apple's runtime enabled")
        XCTAssertEqual(
            try ComposeEngine.target(runtime: nil, registry: registry),
            .engine(name: "hvf", endpoint: layout.dockerEndpoint))
        XCTAssertEqual(try ComposeEngine.target(runtime: "apple", registry: registry), .apple)
    }

    func testAMachineNotSetUpSaysToSetItUp() throws {
        let (registry, _) = try registry(config: #"{"default": "hvf"}"#, installed: false)
        XCTAssertThrowsError(try ComposeEngine.target(runtime: nil, registry: registry)) { error in
            XCTAssertTrue(self.message(error).contains("run `micropod setup`"), self.message(error))
        }
    }

    func testAppleAsTheDefaultKeepsMicropodsComposeOnIt() throws {
        let (registry, _) = try registry(config: #"{"default": "apple"}"#, installed: true)
        XCTAssertEqual(try ComposeEngine.target(runtime: nil, registry: registry), .apple)
        XCTAssertEqual(try ComposeEngine.target(runtime: nil, registry: nil), .apple, "routing off: Apple only")
    }

    func testOtherRuntimesAreRefusedByName() throws {
        let (registry, _) = try registry(config: #"{"default": "hvf"}"#, installed: true)
        XCTAssertThrowsError(try ComposeEngine.target(runtime: "sandbox", registry: registry)) { error in
            XCTAssertTrue(
                self.message(error).contains("Compose via `micropod compose` is not available on runtime 'sandbox'"),
                self.message(error))
        }
        XCTAssertThrowsError(try ComposeEngine.target(runtime: "podman", registry: registry)) { error in
            XCTAssertTrue(self.message(error).contains("unknown runtime 'podman'"), self.message(error))
        }
    }

    // MARK: Running it on the engine

    func testComposeArgumentsAddressTheEngineSocket() {
        let file = URL(fileURLWithPath: "/w/app/compose.yaml")
        XCTAssertEqual(
            ComposeEngine.upArguments(endpoint: "unix:///m/docker.sock", file: file, options: .init()),
            ["--host", "unix:///m/docker.sock", "compose", "--file", "/w/app/compose.yaml", "up", "--detach"])
        XCTAssertEqual(
            ComposeEngine.upArguments(
                endpoint: "unix:///m/docker.sock", file: file,
                options: .init(profiles: ["db", "cache"], projectName: "demo", build: true, pull: true)),
            [
                "--host", "unix:///m/docker.sock", "compose", "--file", "/w/app/compose.yaml", "--project-name",
                "demo", "--profile", "db", "--profile", "cache", "up", "--detach", "--build", "--pull", "always",
            ])
        XCTAssertEqual(
            ComposeEngine.downArguments(endpoint: "unix:///m/docker.sock", file: nil, projectName: "demo"),
            ["--host", "unix:///m/docker.sock", "compose", "--project-name", "demo", "down"])
        XCTAssertEqual(
            ComposeEngine.downArguments(endpoint: "unix:///m/docker.sock", file: file, projectName: nil),
            ["--host", "unix:///m/docker.sock", "compose", "--file", "/w/app/compose.yaml", "down"])
    }

    func testWithoutMicropodsDockerCommandItGivesTheCommandThatWorks() throws {
        let environment = ["HOME": root.path, "MICROPOD_DOCKER_BINARY": root.appendingPathComponent("none").path]
        let fallback = ComposeEngine.dockerCommand(
            endpoint: "unix:///m/docker.sock", file: URL(fileURLWithPath: "/w/my app/compose.yaml"), projectName: nil,
            action: "up -d")
        XCTAssertEqual(fallback, "DOCKER_HOST=unix:///m/docker.sock docker compose -f '/w/my app/compose.yaml' up -d")
        XCTAssertThrowsError(
            try ComposeEngine.dockerBinary(
                engine: "hvf", endpoint: "unix:///m/docker.sock", fallback: fallback, environment: environment)
        ) { error in
            let text = self.message(error)
            XCTAssertTrue(
                text.hasPrefix("Compose via `micropod compose` is not available on the hvf engine here: "), text)
            XCTAssertTrue(text.hasSuffix("\n  \(fallback)"), text)
            XCTAssertFalse(text.localizedCaseInsensitiveContains("xpc"), text)
        }
    }

    /// A stand-in for micropod-docker that records its arguments, answers
    /// `config` with a project name and exits `status` otherwise.
    private func fakeDocker(exiting status: Int32 = 0) throws -> (binary: URL, calls: URL) {
        let binary = root.appendingPathComponent("micropod-docker")
        let calls = root.appendingPathComponent("calls")
        let script = """
            #!/bin/sh
            printf '%s\\n' "$*" >>'\(calls.path)'
            case " $* " in *" config "*) echo '{"name": "demo", "services": {}}'; exit 0 ;; esac
            exit \(status)
            """
        try Data(script.utf8).write(to: binary)
        XCTAssertEqual(chmod(binary.path, 0o755), 0)
        return (binary, calls)
    }

    func testUpAndDownRunMicropodsDockerComposeAgainstTheEngine() async throws {
        let (binary, calls) = try fakeDocker()
        let environment = ["HOME": root.path, "MICROPOD_DOCKER_BINARY": binary.path]
        let file = try directory("app", files: ["compose.yaml"]).appendingPathComponent("compose.yaml")
        try await ComposeEngine.up(
            engine: "hvf", endpoint: "unix:///m/docker.sock", file: file, options: .init(profiles: ["db"]),
            registry: nil, environment: environment)
        try await ComposeEngine.down(
            engine: "hvf", endpoint: "unix:///m/docker.sock", file: nil, projectName: "demo", registry: nil,
            environment: environment)
        XCTAssertEqual(
            try String(contentsOf: calls, encoding: .utf8).split(separator: "\n").map(String.init),
            [
                "--host unix:///m/docker.sock compose --file \(file.path) --profile db up --detach",
                "--host unix:///m/docker.sock compose --file \(file.path) config --format json",
                "--host unix:///m/docker.sock compose --project-name demo down",
            ])
    }

    func testAFailedDockerComposeFailsTheCommandWithItsStatus() async throws {
        let (binary, _) = try fakeDocker(exiting: 3)
        let environment = ["HOME": root.path, "MICROPOD_DOCKER_BINARY": binary.path]
        defer { MicropodCLI.exitOverride = nil }
        do {
            try await ComposeEngine.up(
                engine: "hvf", endpoint: "unix:///m/docker.sock", file: URL(fileURLWithPath: "/w/compose.yaml"),
                options: .init(), registry: nil, environment: environment)
            XCTFail("a failed docker compose up is the command's failure")
        } catch {
            XCTAssertEqual(message(error), "`docker compose up` on the hvf engine exited 3")
            XCTAssertEqual(MicropodCLI.exitOverride, 3)
        }
    }

    // MARK: ps

    func testPsFindsAStackByMicropodsLabelOrDockerComposes() {
        let apple = Micropod_V1_Container.with {
            $0.id = "web"
            $0.labels = ["com.skunkworq.micropod.compose": "shop"]
        }
        let engine = Micropod_V1_Container.with {
            $0.id = "shop-db-1"
            $0.labels = ["com.docker.compose.project": "shop", "com.docker.compose.service": "db"]
        }
        let other = Micropod_V1_Container.with {
            $0.id = "blog-db-1"
            $0.labels = ["com.docker.compose.project": "blog", "com.docker.compose.service": "db"]
        }
        XCTAssertEqual(
            [apple, engine, other].filter { ComposeCommands.inStack($0, "shop") }.map(\.id), ["web", "shop-db-1"])
        XCTAssertEqual(ComposeCommands.serviceName(engine), "db")
        XCTAssertEqual(ComposeCommands.serviceName(apple), "web", "no service label: the container")
    }
}
