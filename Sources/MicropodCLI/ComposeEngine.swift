import Foundation
import MicropodCore
import MicropodRuntime

/// Where `micropod compose up|down` runs a stack.
enum ComposeTarget: Equatable {
    /// Apple's `container` runtime: Micropod's Compose (`ComposeService`).
    case apple
    /// An engine that serves the Docker Engine API at `endpoint` (the hvf
    /// machine): Micropod's own docker compose against it.
    case engine(name: String, endpoint: String)
}

/// `micropod compose` on the engine `micropod run` would use: `--runtime`,
/// else the default engine (`RuntimeRouter.target`). On an engine-only Mac
/// that is the hvf machine, and Apple's runtime is never asked.
///
/// The hvf machine serves the Docker Engine API, so a stack there is run by
/// Micropod's own docker command (`micropod-docker compose`, the one linked
/// as `docker`) against the machine's socket: the same Compose loader,
/// labels and project names as `docker compose` there, so either tool sees
/// and manages what the other made.
enum ComposeEngine {
    struct UpOptions: Equatable {
        var profiles: [String] = []
        /// `--name`: the project name (docker compose's `--project-name`).
        var projectName: String?
        var build = false
        /// `--pull`: pull every image, present or not.
        var pull = false
    }

    // MARK: Choosing the runtime

    /// Where a stack runs. `registry` is nil when routing is off
    /// (`MICROPOD_ENGINES=apple`): Apple's runtime only, as for `micropod run`.
    static func target(runtime: String?, registry: EngineRegistry?) throws -> ComposeTarget {
        guard let registry else { return .apple }
        let name = runtime.map(EngineRegistry.canonicalName) ?? registry.defaultName
        switch name {
        case "apple":
            guard registry.isEnabled("apple") else { throw RuntimeRouter.appleOptIn }
            return .apple
        case "hvf":
            guard let hvf = registry.engine(name) as? HVFEngine else { throw unknownRuntime(name) }
            let missing = hvf.machine.status().missing
            guard missing.isEmpty else {
                throw MicropodError.message(
                    "failedPrecondition: the micropod machine is not set up (missing \(missing.joined(separator: ", "))): "
                        + "run `micropod setup`")
            }
            guard registry.isEnabled(name) else {
                throw MicropodError.message(
                    "failedPrecondition: runtime 'hvf' is disabled: `micropod runtime enable hvf` turns it on")
            }
            return .engine(name: name, endpoint: hvf.machine.layout.dockerEndpoint)
        default:
            guard EngineRegistry.engineNames.contains(name) else { throw unknownRuntime(name) }
            throw MicropodError.message(
                "failedPrecondition: Compose via `micropod compose` is not available on runtime '\(name)': "
                    + "it runs on the hvf machine (`--runtime hvf`) and on Apple's runtime")
        }
    }

    static func unknownRuntime(_ name: String) -> MicropodError {
        .message(
            "failedPrecondition: unknown runtime '\(name)' (known: \(EngineRegistry.engineNames.joined(separator: ", ")))"
        )
    }

    // MARK: Arguments

    /// `micropod-docker` arguments up to and including `compose` and the
    /// project options.
    static func projectArguments(endpoint: String, file: URL?, projectName: String?, profiles: [String] = [])
        -> [String]
    {
        var arguments = ["--host", endpoint, "compose"]
        if let file { arguments += ["--file", file.path] }
        if let projectName { arguments += ["--project-name", projectName] }
        for profile in profiles { arguments += ["--profile", profile] }
        return arguments
    }

    static func upArguments(endpoint: String, file: URL, options: UpOptions) -> [String] {
        var arguments =
            projectArguments(
                endpoint: endpoint, file: file, projectName: options.projectName, profiles: options.profiles)
            + ["up", "--detach"]
        if options.build { arguments.append("--build") }
        if options.pull { arguments += ["--pull", "always"] }
        return arguments
    }

    static func downArguments(endpoint: String, file: URL?, projectName: String?) -> [String] {
        projectArguments(endpoint: endpoint, file: file, projectName: projectName) + ["down"]
    }

    /// The one command that does the same with a docker CLI, for when this
    /// CLI has no docker command of Micropod's to run.
    static func dockerCommand(endpoint: String, file: URL?, projectName: String?, action: String) -> String {
        var words = ["DOCKER_HOST=\(endpoint)", "docker", "compose"]
        if let file { words += ["-f", shellQuoted(file.path)] }
        if let projectName { words += ["-p", shellQuoted(projectName)] }
        return (words + [action]).joined(separator: " ")
    }

    static func shellQuoted(_ word: String) -> String {
        let plain = word.unicodeScalars.allSatisfy {
            CharacterSet.alphanumerics.contains($0) || "/._-+:@%=".unicodeScalars.contains($0)
        }
        return plain && !word.isEmpty ? word : "'" + word.replacingOccurrences(of: "'", with: #"'\''"#) + "'"
    }

    // MARK: Running

    /// Micropod's docker command, or why it cannot be run: Compose through
    /// `micropod compose` is then not available on this engine, and the
    /// error gives the docker command that is.
    static func dockerBinary(
        engine: String, endpoint: String, fallback: String,
        environment: [String: String] = ProcessInfo.processInfo.environment
    ) throws -> URL {
        let install = DockerCommandInstall(
            environment: environment, engineSocket: URL(fileURLWithPath: String(endpoint.trimmingPrefix("unix://"))))
        if let binary = install.trustedBinary() { return binary }
        let why =
            install.binary().map { "\($0.path) does not have a valid code signature, so it is not run" }
            ?? "Micropod's docker command (\(DockerCommandInstall.binaryName)), which runs it there, is not installed "
            + "with this CLI"
        throw MicropodError.message(
            "Compose via `micropod compose` is not available on the \(engine) engine here: \(why). Run instead:\n"
                + "  \(fallback)")
    }

    static func up(
        engine: String, endpoint: String, file: URL, options: UpOptions, registry: EngineRegistry?,
        environment: [String: String] = ProcessInfo.processInfo.environment
    ) async throws {
        let fallback = dockerCommand(endpoint: endpoint, file: file, projectName: options.projectName, action: "up -d")
        let binary = try dockerBinary(engine: engine, endpoint: endpoint, fallback: fallback, environment: environment)
        // As `micropod run` does: a stopped machine is started for the stack.
        if let hvf = registry?.engine(engine) as? HVFEngine { try await hvf.machine.ensureRunning() }
        print(Ansi.paint("compose \(file.path) on the \(engine) engine", Ansi.dim))
        let status = try await run(binary, upArguments(endpoint: endpoint, file: file, options: options))
        try check(status, "docker compose up", engine)
        let name =
            options.projectName
            ?? projectName(binary, projectArguments(endpoint: endpoint, file: file, projectName: nil))
        print(Ansi.ok(name.map { "stack \($0) is up" } ?? "stack is up"))
    }

    static func down(
        engine: String, endpoint: String, file: URL?, projectName: String?, registry: EngineRegistry?,
        environment: [String: String] = ProcessInfo.processInfo.environment
    ) async throws {
        let fallback = dockerCommand(endpoint: endpoint, file: file, projectName: projectName, action: "down")
        let binary = try dockerBinary(engine: engine, endpoint: endpoint, fallback: fallback, environment: environment)
        // Its containers outlive a machine stop, but only a running machine
        // can remove them.
        if let hvf = registry?.engine(engine) as? HVFEngine, !hvf.machine.isServing {
            throw MicropodError.message(
                "failedPrecondition: the hvf machine is not running (\(hvf.machine.status().summary)); "
                    + "start it with `micropod machine start`, then run this again")
        }
        let name =
            projectName ?? self.projectName(binary, projectArguments(endpoint: endpoint, file: file, projectName: nil))
        let status = try await run(binary, downArguments(endpoint: endpoint, file: file, projectName: projectName))
        try check(status, "docker compose down", engine)
        print(Ansi.ok(name.map { "stack \($0) is down" } ?? "stack is down"))
    }

    /// A non-zero exit fails the command with that status; what went wrong
    /// is on stderr already.
    static func check(_ status: Int32, _ command: String, _ engine: String) throws {
        guard status != 0 else { return }
        MicropodCLI.exitOverride = status
        throw MicropodError.message("`\(command)` on the \(engine) engine exited \(status)")
    }

    /// Runs `binary` with this process's standard input, output and error.
    static func run(_ binary: URL, _ arguments: [String]) async throws -> Int32 {
        let process = Process()
        process.executableURL = binary
        process.arguments = arguments
        let status: Int32 = try await withCheckedThrowingContinuation { continuation in
            process.terminationHandler = { continuation.resume(returning: $0.terminationStatus) }
            do {
                try process.run()
            } catch {
                process.terminationHandler = nil
                continuation.resume(throwing: error)
            }
        }
        withExtendedLifetime(process) {}
        return status
    }

    /// The project name docker compose gives the file (its `name:`, else
    /// its directory's), from `config`; nil when that cannot be read.
    static func projectName(_ binary: URL, _ project: [String]) -> String? {
        let process = Process()
        process.executableURL = binary
        process.arguments = project + ["config", "--format", "json"]
        let output = Pipe()
        process.standardOutput = output
        process.standardError = FileHandle.nullDevice
        guard (try? process.run()) != nil else { return nil }
        let data = output.fileHandleForReading.readDataToEndOfFile()
        process.waitUntilExit()
        guard process.terminationStatus == 0,
            let json = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
            let name = json["name"] as? String, !name.isEmpty
        else { return nil }
        return name
    }
}
