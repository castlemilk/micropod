import Foundation
import MicropodCore
import MicropodRuntime

enum ComposeCommands {
    static func dispatch(_ args: [String], _ services: Services) async throws {
        guard let sub = args.first else {
            throw UsageError(message: "compose up|down|ps <file-or-name>")
        }
        switch sub {
        case "up": try await up(Array(args.dropFirst()), services)
        case "down": try await down(Array(args.dropFirst()), services)
        case "ps": try await ps(Array(args.dropFirst()), services)
        case "config": try await config(Array(args.dropFirst()), services)
        default:
            throw UsageError(message: "unknown compose subcommand '\(sub)'")
        }
    }

    /// Parses the Compose file and prints what loading it warned about on
    /// stderr, as docker compose prints WARN lines.
    static func parse(_ url: URL, _ services: Services) async throws -> Micropod_V1_ComposeSpec {
        let parsed = try await services.compose.parseWithWarnings(url: url)
        for warning in parsed.warnings {
            fputs("warning: \(warning)\n", stderr)
        }
        return parsed.spec
    }

    /// The names a Compose file is found by in a directory, in Docker
    /// Compose's order: compose-go's `cli.DefaultFileNames`, which docker
    /// compose and Micropod's own `docker compose` (`dockercli/`) load with.
    static let defaultFileNames = ["compose.yaml", "compose.yml", "docker-compose.yml", "docker-compose.yaml"]

    /// The Compose files in `directory`, in `defaultFileNames` order.
    static func composeFiles(in directory: URL) -> [URL] {
        defaultFileNames.map { directory.appendingPathComponent($0) }.filter { isFile($0.path) }
    }

    /// The Compose file a command names: a file, or a directory (the
    /// working directory when nothing is named) holding one of
    /// `defaultFileNames`. With more than one there, the first is used and
    /// the others are named on stderr, as docker compose does.
    static func resolveSpecPath(_ pathArg: String?) throws -> URL {
        let raw = pathArg ?? FileManager.default.currentDirectoryPath
        let url = URL(fileURLWithPath: raw)
        if isFile(url.path) { return url }
        var isDirectory: ObjCBool = false
        guard FileManager.default.fileExists(atPath: url.path, isDirectory: &isDirectory), isDirectory.boolValue
        else {
            throw MicropodError.message("no such Compose file or directory: \(url.path)")
        }
        let found = composeFiles(in: url)
        guard let first = found.first else {
            throw MicropodError.message(
                "no Compose file in \(url.path): looked for \(defaultFileNames.joined(separator: ", "))")
        }
        if found.count > 1 {
            let names = found.map(\.lastPathComponent).joined(separator: ", ")
            fputs("warning: found multiple Compose files (\(names)); using \(first.lastPathComponent)\n", stderr)
        }
        return first
    }

    private static func isFile(_ path: String) -> Bool {
        var isDirectory: ObjCBool = false
        return FileManager.default.fileExists(atPath: path, isDirectory: &isDirectory) && !isDirectory.boolValue
    }

    static func up(_ args: [String], _ services: Services) async throws {
        let parsed = try parseArgs(
            args,
            boolFlags: ["--pull", "--build"],
            valueFlags: ["--profile", "--name", "--runtime"],
            commandName: "compose up")
        let specURL = try resolveSpecPath(parsed.positionals.first)
        let profiles = parsed.values("--profile").flatMap { $0.split(separator: ",").map(String.init) }
        let target = try ComposeEngine.target(
            runtime: parsed.value("--runtime"), registry: services.runtime.router?.registry)
        if case .engine(let name, let endpoint) = target {
            try await ComposeEngine.up(
                engine: name, endpoint: endpoint, file: specURL,
                options: .init(
                    profiles: profiles, projectName: parsed.value("--name"), build: parsed.has("--build"),
                    pull: parsed.has("--pull")),
                registry: services.runtime.router?.registry)
            return
        }
        let spec = try await parse(specURL, services)
        let plan = try services.compose.plan(spec: spec, enabledProfiles: Set(profiles))
        guard !plan.steps.isEmpty else {
            print("Nothing to do — no active services in \(specURL.lastPathComponent)")
            return
        }
        print(Ansi.paint("compose \(plan.composeName): \(plan.steps.count) steps from \(specURL.path)", Ansi.dim))
        let stream = await services.compose.up(plan: plan)
        for try await message in stream {
            print("  \(message)")
        }
        print(Ansi.ok("stack \(plan.composeName) is up"))
    }

    static func down(_ args: [String], _ services: Services) async throws {
        let parsed = try parseArgs(args, boolFlags: [], valueFlags: ["--runtime"], commandName: "compose down")
        let named = parsed.positionals.first.flatMap { $0.isEmpty ? nil : $0 }
        let target = try ComposeEngine.target(
            runtime: parsed.value("--runtime"), registry: services.runtime.router?.registry)
        if case .engine(let name, let endpoint) = target {
            // A stack by name, or the stack of the Compose file here.
            let file = named == nil ? try resolveSpecPath(nil) : nil
            try await ComposeEngine.down(
                engine: name, endpoint: endpoint, file: file, projectName: named,
                registry: services.runtime.router?.registry)
            return
        }
        var composeName = named ?? ""
        if composeName.isEmpty, parsed.positionals.isEmpty {
            let spec = try await parse(try resolveSpecPath(nil), services)
            composeName = spec.name
        }
        guard !composeName.isEmpty else {
            throw UsageError(message: "compose down <name> (or run from a directory containing a compose file)")
        }
        try await services.compose.down(composeName: composeName)
        print(Ansi.ok("stack \(composeName) is down"))
    }

    /// The containers of a stack on every enabled engine, as `micropod ps`
    /// lists them: Micropod's Compose label on Apple's runtime, docker
    /// compose's project label on an engine (`ComposeEngine`).
    static func ps(_ args: [String], _ services: Services) async throws {
        let parsed = try parseArgs(args, boolFlags: [], valueFlags: [], commandName: "compose ps")
        guard let composeName = parsed.positionals.first else {
            throw UsageError(message: "compose ps <name>")
        }
        let containers = try await services.containers.list().filter { inStack($0, composeName) }
        if MicropodCLI.jsonOutput {
            emitJSON(containers)
            return
        }
        let rows = containers.map { container -> [String] in
            [
                serviceName(container),
                container.id,
                Ansi.state(container.state),
                container.ipv4Address.isEmpty ? "—" : container.ipv4Address,
            ]
        }
        print(renderTable(headers: ["SERVICE", "CONTAINER", "STATE", "IP"], rows: rows))
    }

    /// Labels that name a container's stack and service: Micropod's
    /// Compose (`ComposeService`), then docker compose's.
    static let stackLabels = ["com.skunkworq.micropod.compose", "com.docker.compose.project"]
    static let serviceLabels = ["com.skunkworq.micropod.service", "com.docker.compose.service"]

    static func inStack(_ container: Micropod_V1_Container, _ name: String) -> Bool {
        stackLabels.contains { container.labels[$0] == name }
    }

    static func serviceName(_ container: Micropod_V1_Container) -> String {
        serviceLabels.lazy.compactMap { container.labels[$0] }.first ?? container.id
    }

    static func config(_ args: [String], _ services: Services) async throws {
        let parsed = try parseArgs(
            args,
            boolFlags: [],
            valueFlags: ["--profile"],
            commandName: "compose config")
        let spec = try await parse(try resolveSpecPath(parsed.positionals.first), services)
        let profiles = Set(parsed.values("--profile"))
        let plan = try services.compose.plan(spec: spec, enabledProfiles: profiles)
        print("compose name: \(plan.composeName)")
        print("steps:")
        for step in plan.steps {
            switch step {
            case .network(let network):
                print("  network  \(network.name)")
            case .volume(let volume):
                print("  volume   \(volume.name)")
            case .pull(let image, _):
                print("  pull     \(image)")
            case .build(_, let tag):
                print("  build    \(tag)")
            case .run(let request):
                print("  run      \(request.name ?? request.image)")
            case .readiness(let service):
                print("  probe    \(service.containerName): \(service.healthcheckCommand)")
            }
        }
    }
}
