import Foundation
import MicropodCore
import MicropodRuntime

/// CLI commands for lifecycle local domains (`micropod domain …`) and opt-in local HTTPS (`micropod https …`).
enum LocalNetworkingCommands {
    // MARK: - `micropod domain`

    static func mainDomain(_ rawArgs: [String]) async -> Int32 {
        var json = false
        var args: [String] = []
        for arg in rawArgs {
            if arg == "--json" { json = true } else { args.append(arg) }
        }
        let sub = args.first ?? "status"
        let rest = Array(args.dropFirst())
        do {
            switch sub {
            case "help", "--help", "-h":
                print(domainHelp)
                return ExitCode.ok
            case "status":
                try domainStatus(rest, json: json)
            case "ls", "list":
                try domainList(rest, json: json)
            case "install-resolver":
                try domainInstallResolver(rest, json: json)
            case "uninstall-resolver":
                try domainUninstallResolver(rest, json: json)
            default:
                FileHandle.standardError.write(
                    Data("usage: unknown domain subcommand '\(sub)' — run `micropod domain --help`\n".utf8))
                return ExitCode.usage
            }
            return ExitCode.ok
        } catch {
            FileHandle.standardError.write(Data("error: \(error.localizedDescription)\n".utf8))
            return ExitCode.failure
        }
    }

    private struct DomainStatusOutput: Encodable {
        let ownedSuffix: String
        let listenAddress: String
        let listenPort: UInt16
        let ttlSeconds: UInt32
        let resolverFilePath: String
        let resolverInstalled: Bool
        let activeRecordCount: Int
        let totalRecordCount: Int
        let resolutionProof: String
    }

    private static func domainConfig(from args: [String]) throws -> (LocalDomainConfig, URL, URL) {
        let suffix = flagValue("--suffix", in: args) ?? LocalDomainConfig.defaultOwnedSuffix
        let port = flagValue("--port", in: args).flatMap(UInt16.init) ?? 53535
        let resolverDir = URL(
            fileURLWithPath: flagValue("--resolver-dir", in: args) ?? "/etc/resolver",
            isDirectory: true)
        let stateURL =
            flagValue("--state-file", in: args).map { URL(fileURLWithPath: $0) }
            ?? LocalDomainRegistry.defaultStateURL
        let config = try LocalDomainConfig(ownedSuffix: suffix, listenPort: port)
        return (config, resolverDir, stateURL)
    }

    private static func domainStatus(_ args: [String], json: Bool) throws {
        let (config, resolverDir, stateURL) = try domainConfig(from: args)
        let registry = try LocalDomainRegistry(config: config, stateURL: stateURL)
        let resolver = ScopedMacOSResolverManager(config: config, resolverDirectory: resolverDir)
        let records = registry.listRecords()
        let active = records.filter(\.active).count
        let installed = resolver.isInstalled()
        let output = DomainStatusOutput(
            ownedSuffix: config.ownedSuffix,
            listenAddress: config.listenAddress,
            listenPort: config.listenPort,
            ttlSeconds: config.ttlSeconds,
            resolverFilePath: resolver.resolverFileURL.path,
            resolverInstalled: installed,
            activeRecordCount: active,
            totalRecordCount: records.count,
            resolutionProof: installed
                ? LocalDomainResolutionProof.scopedMacOSResolver.rawValue
                : LocalDomainResolutionProof.guestHostsOnly.rawValue)
        if json {
            try printJSON(output)
        } else {
            print("owned suffix:     \(output.ownedSuffix)")
            print("dns responder:    \(output.listenAddress):\(output.listenPort) (TTL \(output.ttlSeconds)s)")
            print("macos resolver:   \(output.resolverFilePath) (\(installed ? "installed" : "not installed"))")
            print("active records:   \(output.activeRecordCount) / \(output.totalRecordCount)")
            print("resolution proof: \(output.resolutionProof)")
        }
    }

    private static func domainList(_ args: [String], json: Bool) throws {
        let (config, _, stateURL) = try domainConfig(from: args)
        let registry = try LocalDomainRegistry(config: config, stateURL: stateURL)
        let records = registry.listRecords()
        if json {
            try printJSON(records)
            return
        }
        if records.isEmpty {
            print("No local domain records registered under *.\(config.ownedSuffix).")
            return
        }
        for rec in records {
            let state = rec.active ? "active" : "stopped"
            let v6 = rec.ipv6.map { " / \($0)" } ?? ""
            print("\(rec.fqdn)\t\(rec.ipv4)\(v6)\t\(rec.kind.rawValue)\t\(state)\tttl=\(rec.ttlSeconds)s")
        }
    }

    private static func domainInstallResolver(_ args: [String], json: Bool) throws {
        let (config, resolverDir, _) = try domainConfig(from: args)
        let resolver = ScopedMacOSResolverManager(config: config, resolverDirectory: resolverDir)
        try resolver.install()
        if json {
            try printJSON(["installed": resolver.resolverFileURL.path, "ownedSuffix": config.ownedSuffix])
        } else {
            print("Installed scoped macOS resolver: \(resolver.resolverFileURL.path)")
        }
    }

    private static func domainUninstallResolver(_ args: [String], json: Bool) throws {
        let (config, resolverDir, _) = try domainConfig(from: args)
        let resolver = ScopedMacOSResolverManager(config: config, resolverDirectory: resolverDir)
        try resolver.uninstall()
        if json {
            try printJSON(["uninstalled": resolver.resolverFileURL.path, "ownedSuffix": config.ownedSuffix])
        } else {
            print("Removed Micropod-owned resolver file: \(resolver.resolverFileURL.path)")
        }
    }

    // MARK: - `micropod https`

    static func mainHTTPS(_ rawArgs: [String]) async -> Int32 {
        var json = false
        var args: [String] = []
        for arg in rawArgs {
            if arg == "--json" { json = true } else { args.append(arg) }
        }
        let sub = args.first ?? "status"
        let rest = Array(args.dropFirst())
        do {
            switch sub {
            case "help", "--help", "-h":
                print(httpsHelp)
                return ExitCode.ok
            case "status":
                try httpsStatus(rest, json: json)
            case "init":
                try httpsInit(rest, json: json)
            case "rotate":
                try httpsRotate(rest, json: json)
            case "uninstall":
                try httpsUninstall(rest, json: json)
            default:
                FileHandle.standardError.write(
                    Data("usage: unknown https subcommand '\(sub)' — run `micropod https --help`\n".utf8))
                return ExitCode.usage
            }
            return ExitCode.ok
        } catch {
            FileHandle.standardError.write(Data("error: \(error.localizedDescription)\n".utf8))
            return ExitCode.failure
        }
    }

    private static func httpsCA(from args: [String]) throws -> LocalDevelopmentCA {
        let suffix = flagValue("--suffix", in: args) ?? LocalDomainConfig.defaultOwnedSuffix
        let dir =
            flagValue("--ca-dir", in: args).map { URL(fileURLWithPath: $0, isDirectory: true) }
            ?? LocalDevelopmentCA.defaultDirectory
        let config = try LocalDomainConfig(ownedSuffix: suffix)
        return try LocalDevelopmentCA(config: config, directory: dir)
    }

    private static func httpsStatus(_ args: [String], json: Bool) throws {
        let ca = try httpsCA(from: args)
        let status = ca.status()
        if json {
            try printJSON(status)
        } else {
            print("owned suffix:        \(status.ownedSuffix)")
            print("trust state:         \(status.trustState.rawValue)")
            print("enabled:             \(status.isEnabled ? "yes" : "no (disabled until CA trust is established)")")
            print("ca generation:       \(status.generation)")
            print("ca directory:        \(status.caDirectoryPath)")
            print("separate from MITM:  \(status.isSeparateFromSandboxCA ? "yes" : "no")")
            if let fp = status.caFingerprintSHA256 {
                print("ca sha256:           \(fp)")
            }
        }
    }

    private static func httpsInit(_ args: [String], json: Bool) throws {
        let ca = try httpsCA(from: args)
        let trust = args.contains("--trust-established")
        let status = try ca.initialize(markTrusted: trust)
        if json {
            try printJSON(status)
        } else {
            print("Initialized local development HTTPS CA (gen \(status.generation)) at \(ca.caCertificateURL.path)")
            if !status.isEnabled {
                print(
                    "Local HTTPS remains disabled until you explicitly trust \(ca.caCertificateURL.path) in macOS Keychain."
                )
            }
        }
    }

    private static func httpsRotate(_ args: [String], json: Bool) throws {
        let ca = try httpsCA(from: args)
        let status = try ca.rotateCA()
        if json {
            try printJSON(status)
        } else {
            print("Rotated local development HTTPS CA to generation \(status.generation).")
        }
    }

    private static func httpsUninstall(_ args: [String], json: Bool) throws {
        let ca = try httpsCA(from: args)
        try ca.uninstall()
        let status = ca.status()
        if json {
            try printJSON(status)
        } else {
            print("Removed Micropod-owned local HTTPS CA files under \(ca.directory.path).")
        }
    }

    // MARK: - Helpers

    private static func flagValue(_ flag: String, in args: [String]) -> String? {
        guard let idx = args.firstIndex(of: flag), idx + 1 < args.count else { return nil }
        return args[idx + 1]
    }

    private static func printJSON<T: Encodable>(_ value: T) throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        encoder.dateEncodingStrategy = .iso8601
        let data = try encoder.encode(value)
        if let text = String(data: data, encoding: .utf8) {
            print(text)
        }
    }

    private static let domainHelp = """
        Usage: micropod domain <subcommand> [options]

        Subcommands:
          status                Show owned local domain suffix, DNS responder, and macOS resolver state
          ls                    List lifecycle-registered local domain records
          install-resolver      Install scoped /etc/resolver/<suffix> owned by Micropod
          uninstall-resolver    Remove only Micropod's owned resolver file

        Options:
          --suffix <domain>     Owned domain suffix (default: micropod.test; .local is refused)
          --port <port>         Local DNS responder UDP port (default: 53535)
          --resolver-dir <dir>  Resolver directory override (default: /etc/resolver)
          --json                Emit machine-readable JSON
        """

    private static let httpsHelp = """
        Usage: micropod https <subcommand> [options]

        Subcommands:
          status                Show opt-in local HTTPS CA trust state and generation
          init                  Initialize local development CA (stays disabled until trusted)
          rotate                Rotate local development CA keypair while preserving service routes
          uninstall             Remove only Micropod-owned local HTTPS CA files

        Options:
          --suffix <domain>     Owned domain suffix (default: micropod.test)
          --ca-dir <dir>        CA directory override (default: ~/.micropod/local-https/ca)
          --trust-established   Mark CA trust as explicitly established after Keychain trust setup
          --json                Emit machine-readable JSON
        """
}
