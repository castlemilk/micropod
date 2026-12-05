import Darwin
import Foundation
import MicropodCore
import Security

/// `micropod docker cli install|status|uninstall`: Micropod's own docker
/// command, `micropod-docker` (Go, `dockercli/` in the repository, signed
/// inside Micropod.app), linked as `docker` and `docker-compose`.
///
/// It is Micropod's program, not Docker's: nothing here downloads, copies
/// or starts anything from Docker. The links point into the app bundle
/// (`/Applications/Micropod.app` or `~/.micropod/current/Micropod.app`),
/// so every update of the app updates the command.
///
/// Where the links go:
/// - `~/.micropod/bin/docker` and `docker-compose`: always. The directory
///   holds only Micropod's links, which is why a launchd-started CI runner
///   can put it on its PATH without letting a job shadow anything else.
///   Something there that is not Micropod's is refused, never replaced.
/// - `~/.local/bin/docker` and `docker-compose` (`MICROPOD_DOCKER_LINK_DIR`
///   overrides the directory): for interactive shells, only where the name
///   is free or already Micropod's. Another program's `docker` is left
///   alone and reported.
///
/// `uninstall` removes only links that point at a `micropod-docker`, and
/// restores nothing, because nothing was replaced.
///
/// Trust: a CI job on a rig runs as the rig's user and can replace any of
/// these links or the user's files. `status` reports a link that points
/// elsewhere, and a binary whose code signature no longer validates (or,
/// for a Developer ID build, is not signed by the app's team), as
/// `modified`; `install` puts the links back.
public struct DockerCommandInstall: Sendable {
    public static let binaryName = "micropod-docker"
    public static let linkNames = ["docker", "docker-compose"]
    /// `<micropod home>/docker-command.json`.
    public static let recordName = "docker-command.json"
    /// The app-bundle path of the binary.
    public static let bundledPath = "Contents/MacOS/micropod-docker"

    public let home: URL
    /// `~/.micropod`.
    public let micropodHome: URL
    /// `~/.micropod/bin`: Micropod's links only.
    public let micropodBin: URL
    /// `~/.local/bin`, or `MICROPOD_DOCKER_LINK_DIR`.
    public let userBin: URL
    /// The machine's Docker socket.
    public let engineSocket: URL
    let environment: [String: String]
    /// The executable whose app bundle is preferred (the running CLI).
    let current: URL
    let runner: any HVFCommandRunning
    /// The binary's code signature check (`signature`); replaced in tests.
    let signatureCheck: @Sendable (URL) -> String

    public init(
        environment: [String: String], engineSocket: URL, current: URL = CLIInstall.currentExecutable(),
        runner: any HVFCommandRunning = HVFProcessRunner(timeout: .seconds(10)),
        signatureCheck: @escaping @Sendable (URL) -> String = DockerCommandInstall.signature
    ) {
        let home = URL(fileURLWithPath: environment["HOME"].flatMap { $0.isEmpty ? nil : $0 } ?? NSHomeDirectory())
        self.home = home
        micropodHome = home.appendingPathComponent(".micropod")
        micropodBin = micropodHome.appendingPathComponent("bin")
        if let dir = environment["MICROPOD_DOCKER_LINK_DIR"], !dir.isEmpty {
            userBin = URL(fileURLWithPath: NSString(string: dir).expandingTildeInPath)
        } else {
            userBin = home.appendingPathComponent(".local/bin")
        }
        self.engineSocket = engineSocket
        self.environment = environment
        self.current = current
        self.runner = runner
        self.signatureCheck = signatureCheck
    }

    public var recordURL: URL { micropodHome.appendingPathComponent(Self.recordName) }

    // MARK: Finding the binary

    /// The `micropod-docker` to link, at a path that stays valid across
    /// updates: `MICROPOD_DOCKER_BINARY`; else the bundle the running CLI
    /// is in, named by its stable path (`~/.micropod/current/Micropod.app`
    /// or `/Applications/Micropod.app` when either is that bundle); else
    /// either of those that has one. nil when no Micropod with the command
    /// is installed (a development build).
    public func binary() -> URL? {
        let fm = FileManager.default
        if let explicit = environment["MICROPOD_DOCKER_BINARY"], !explicit.isEmpty {
            let url = URL(fileURLWithPath: NSString(string: explicit).expandingTildeInPath)
            return fm.isExecutableFile(atPath: url.path) ? url : nil
        }
        let stable = [
            micropodHome.appendingPathComponent("current/Micropod.app"),
            URL(fileURLWithPath: "/Applications/Micropod.app"),
        ]
        func resolved(_ url: URL) -> String { url.resolvingSymlinksInPath().standardizedFileURL.path }
        if let running = CLIInstall.kind(of: current).appBundle {
            let inRunning = running.appendingPathComponent(Self.bundledPath)
            if fm.isExecutableFile(atPath: inRunning.path) {
                if let same = stable.first(where: { resolved($0) == resolved(running) }) {
                    return same.appendingPathComponent(Self.bundledPath)
                }
                return inRunning
            }
        }
        let beside = current.resolvingSymlinksInPath().deletingLastPathComponent().appendingPathComponent(
            Self.binaryName)
        if fm.isExecutableFile(atPath: beside.path) { return beside }
        return stable.map { $0.appendingPathComponent(Self.bundledPath) }.first {
            fm.isExecutableFile(atPath: $0.path)
        }
    }

    /// A path whose link (or the file itself) is a `micropod-docker`.
    public static func isMicropodDocker(_ path: String) -> Bool {
        URL(fileURLWithPath: path).resolvingSymlinksInPath().lastPathComponent == binaryName
    }

    // MARK: Links

    public enum LinkState: String, Codable, Sendable, Equatable {
        /// A link to the binary this install uses.
        case ours
        /// A link to another `micropod-docker` (another bundle): Micropod's,
        /// repointed by `install`.
        case stale
        /// Nothing there.
        case absent
        /// Something that is not Micropod's: never touched.
        case foreign
    }

    public struct Link: Codable, Sendable, Equatable {
        public var path: String
        public var state: LinkState
        /// What the link points at, or what is there.
        public var target: String?
    }

    func link(_ url: URL, binary: URL?) -> Link {
        let fm = FileManager.default
        if let target = try? fm.destinationOfSymbolicLink(atPath: url.path) {
            let absolute = URL(fileURLWithPath: target, relativeTo: url.deletingLastPathComponent()).standardizedFileURL
            if let binary, absolute.path == binary.standardizedFileURL.path {
                return Link(path: url.path, state: .ours, target: target)
            }
            if absolute.lastPathComponent == Self.binaryName {
                return Link(path: url.path, state: .stale, target: target)
            }
            return Link(path: url.path, state: .foreign, target: target)
        }
        var info = stat()
        guard lstat(url.path, &info) == 0 else { return Link(path: url.path, state: .absent, target: nil) }
        return Link(
            path: url.path, state: .foreign, target: info.st_mode & S_IFMT == S_IFDIR ? "a directory" : "a file")
    }

    /// Every link this install manages, as it is now.
    public func links(binary: URL?) -> [Link] {
        [micropodBin, userBin].flatMap { dir in
            Self.linkNames.map { link(dir.appendingPathComponent($0), binary: binary) }
        }
    }

    /// What `install` did.
    public struct Outcome: Codable, Sendable, Equatable {
        public var actions: [String]
        public var notes: [String]
    }

    /// `<home>/docker-command.json`: the links `install` made.
    public struct Record: Codable, Sendable, Equatable {
        public var binary: String
        public var links: [String]
        public var installedAt: Date
    }

    /// Links `docker` and `docker-compose` to the binary. Idempotent.
    /// Refuses (changing nothing) when the binary is missing or
    /// `~/.micropod/bin` holds something that is not Micropod's.
    public func install() throws -> Outcome {
        guard let binary = binary() else {
            throw MicropodError.message(
                "failedPrecondition: this Micropod has no \(Self.binaryName) (a development build?): install the "
                    + "Micropod app, or set MICROPOD_DOCKER_BINARY to a built dockercli")
        }
        let current = links(binary: binary)
        let blocked = current.filter { $0.state == .foreign && $0.path.hasPrefix(micropodBin.path + "/") }
        if !blocked.isEmpty {
            throw MicropodError.message(
                "failedPrecondition: "
                    + blocked.map { "\($0.path) is not Micropod's (\($0.target ?? "?"))" }.joined(separator: "; ")
                    + ": \(micropodBin.path) holds only Micropod's links; move it away and run this again")
        }
        var actions: [String] = []
        var notes: [String] = []
        var made: [String] = []
        for entry in current {
            let url = URL(fileURLWithPath: entry.path)
            switch entry.state {
            case .ours:
                actions.append("\(entry.path) -> \(binary.path) (unchanged)")
                made.append(entry.path)
            case .absent, .stale:
                try FileManager.default.createDirectory(
                    at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
                try Self.swapLink(at: url, to: binary)
                actions.append(
                    "\(entry.path) -> \(binary.path) (\(entry.state == .absent ? "linked" : "repointed"))")
                made.append(entry.path)
            case .foreign:
                notes.append(
                    "left \(entry.path) alone: it is not Micropod's (\(entry.target ?? "?")); "
                        + "\(micropodBin.appendingPathComponent(url.lastPathComponent).path) is Micropod's")
            }
        }
        let record = Record(
            binary: binary.path, links: made,
            installedAt: (try? loadRecord())?.installedAt ?? Date())
        try saveRecord(record)
        let status = status(binary: binary, runBinary: false)
        notes += status.notes
        return Outcome(actions: actions, notes: notes)
    }

    /// Repoints the links that are Micropod's at `binary` (after the app
    /// moved); creates nothing and touches nothing else.
    @discardableResult
    public func refreshLinks() throws -> [String] {
        guard let binary = binary(), (try? loadRecord()) != nil else { return [] }
        var changed: [String] = []
        for entry in links(binary: binary) where entry.state == .stale {
            try Self.swapLink(at: URL(fileURLWithPath: entry.path), to: binary)
            changed.append(entry.path)
        }
        return changed
    }

    /// Removes the links that point at a `micropod-docker`, and the record.
    public func uninstall() throws -> Outcome {
        var actions: [String] = []
        var notes: [String] = []
        for entry in links(binary: binary()) {
            switch entry.state {
            case .ours, .stale:
                guard unlink(entry.path) == 0 || errno == ENOENT else {
                    throw MicropodError.message("internal: unlink \(entry.path): \(String(cString: strerror(errno)))")
                }
                actions.append("removed \(entry.path)")
            case .foreign:
                notes.append("left \(entry.path) alone: it is not Micropod's (\(entry.target ?? "?"))")
            case .absent:
                break
            }
        }
        if unlink(recordURL.path) == 0 { actions.append("removed \(recordURL.path)") }
        rmdir(micropodBin.path)  // only when empty
        if actions.isEmpty { actions.append("Micropod's docker command was not installed") }
        return Outcome(actions: actions, notes: notes)
    }

    static func swapLink(at url: URL, to target: URL) throws {
        let staging = url.deletingLastPathComponent().appendingPathComponent(
            ".\(url.lastPathComponent).link-\(getpid())")
        try? FileManager.default.removeItem(at: staging)
        try FileManager.default.createSymbolicLink(atPath: staging.path, withDestinationPath: target.path)
        guard rename(staging.path, url.path) == 0 else {
            let reason = String(cString: strerror(errno))
            try? FileManager.default.removeItem(at: staging)
            throw MicropodError.message("internal: linking \(url.path): \(reason)")
        }
    }

    public func loadRecord() throws -> Record? {
        let data: Data
        do {
            data = try Data(contentsOf: recordURL)
        } catch CocoaError.fileReadNoSuchFile {
            return nil
        }
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        return try decoder.decode(Record.self, from: data)
    }

    func saveRecord(_ record: Record) throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
        encoder.dateEncodingStrategy = .iso8601
        try HVFFiles.writeAtomically(try encoder.encode(record), to: recordURL, mode: 0o644)
    }

    // MARK: Status

    /// `micropod docker cli status --json`: the fields Cuttlefish reads
    /// (`installed`, `path`, `version`, `winsOnPath`, `otherDocker`,
    /// `engine`, `endpoint`, `modified`) and the details behind them.
    public struct Status: Codable, Sendable, Equatable {
        /// `~/.micropod/bin/docker` is Micropod's and its binary runs.
        public var installed: Bool
        /// The `docker` a caller with this PATH reaches when it is
        /// Micropod's, else `~/.micropod/bin/docker` when that is.
        public var path: String?
        /// `docker --version`'s version (`29.0.0+micropod.<release>`).
        public var version: String?
        /// The first `docker` on PATH is Micropod's.
        public var winsOnPath: Bool
        /// The `docker` on PATH that comes before Micropod's (or the only
        /// one, when Micropod's is not on PATH).
        public var otherDocker: String?
        /// The machine's Docker socket, and as a docker host.
        public var engine: String
        public var endpoint: String
        /// A link or the binary is not what Micropod installed.
        public var modified: Bool
        public var binary: String?
        /// The binary's code signature: `valid`, `invalid`, `wrong team`
        /// or `missing`.
        public var signature: String
        public var links: [Link]
        /// `~/.micropod/bin` and the user link directory are on PATH.
        public var micropodBinOnPath: Bool
        public var userBinOnPath: Bool
        public var notes: [String]

        /// `path`, `version` and `otherDocker` are null, not absent, when
        /// there is none: a reader can tell "none" from an older Micropod.
        public func encode(to encoder: any Encoder) throws {
            var c = encoder.container(keyedBy: CodingKeys.self)
            try c.encode(installed, forKey: .installed)
            try c.encode(path, forKey: .path)
            try c.encode(version, forKey: .version)
            try c.encode(winsOnPath, forKey: .winsOnPath)
            try c.encode(otherDocker, forKey: .otherDocker)
            try c.encode(engine, forKey: .engine)
            try c.encode(endpoint, forKey: .endpoint)
            try c.encode(modified, forKey: .modified)
            try c.encode(binary, forKey: .binary)
            try c.encode(signature, forKey: .signature)
            try c.encode(links, forKey: .links)
            try c.encode(micropodBinOnPath, forKey: .micropodBinOnPath)
            try c.encode(userBinOnPath, forKey: .userBinOnPath)
            try c.encode(notes, forKey: .notes)
        }
    }

    /// The status; `runBinary` asks the binary for its version.
    public func status(runBinary: Bool = true) -> Status {
        status(binary: binary(), runBinary: runBinary)
    }

    func status(binary: URL?, runBinary: Bool) -> Status {
        let links = links(binary: binary)
        let pathDirs = (environment["PATH"] ?? "").split(separator: ":").map(String.init).filter { !$0.isEmpty }
        func onPath(_ dir: URL) -> Bool {
            pathDirs.contains { URL(fileURLWithPath: $0).standardizedFileURL.path == dir.standardizedFileURL.path }
        }
        var first: String?
        var ours: String?
        var other: String?
        for dir in pathDirs {
            let candidate = URL(fileURLWithPath: dir).appendingPathComponent("docker").path
            guard FileManager.default.isExecutableFile(atPath: candidate) else { continue }
            if first == nil { first = candidate }
            if Self.isMicropodDocker(candidate) {
                if ours == nil { ours = candidate }
            } else if ours == nil, other == nil {
                other = candidate
            }
        }
        let main = links.first { $0.path == micropodBin.appendingPathComponent("docker").path }
        let signature = binary.map(signatureCheck) ?? "missing"
        let recorded = (try? loadRecord())?.links ?? []
        // A link Micropod made that is now something else, or gone. One
        // that points at another Micropod bundle (the app moved) is stale,
        // not modified.
        let replaced = links.filter { recorded.contains($0.path) && ($0.state == .foreign || $0.state == .absent) }
        var version: String?
        if runBinary, let binary, main?.state == .ours {
            version = Self.version(binary, runner: runner, environment: environment)
        }
        let installed = main?.state == .ours && binary != nil && (!runBinary || version != nil)
        let path = ours ?? (installed ? micropodBin.appendingPathComponent("docker").path : nil)
        var status = Status(
            installed: installed, path: path, version: version, winsOnPath: first != nil && first == ours,
            otherDocker: other, engine: engineSocket.path, endpoint: "unix://" + engineSocket.path,
            modified: !replaced.isEmpty || (installed && signature != "valid"), binary: binary?.path,
            signature: signature, links: links, micropodBinOnPath: onPath(micropodBin), userBinOnPath: onPath(userBin),
            notes: [])
        status.notes = notes(status, replaced: replaced)
        return status
    }

    func notes(_ s: Status, replaced: [Link]) -> [String] {
        var notes: [String] = []
        guard s.binary != nil else {
            return ["this Micropod has no \(Self.binaryName) (a development build?): install the Micropod app"]
        }
        if !s.installed, (try? loadRecord()) == nil {
            notes.append("Micropod's docker command is not installed: `micropod docker cli install`")
        }
        for link in replaced {
            notes.append(
                "\(link.path) was Micropod's and is now \(link.target ?? "gone") (something changed it after install; "
                    + "a job on this rig runs as you and can): `micropod docker cli install` restores it")
        }
        for link in s.links where link.state == .stale {
            notes.append(
                "\(link.path) points at another Micropod's docker (\(link.target ?? "?")): "
                    + "`micropod docker cli install` repoints it")
        }
        if s.installed, s.signature != "valid" {
            notes.append(
                "\(s.binary ?? Self.binaryName)'s code signature is \(s.signature): reinstall Micropod")
        }
        if let other = s.otherDocker {
            let dir = s.userBinOnPath ? userBin.path : micropodBin.path
            notes.append(
                "\(other) comes first on PATH, so `docker` is not Micropod's: put \(dir) before "
                    + "\(URL(fileURLWithPath: other).deletingLastPathComponent().path) "
                    + "(export PATH=\"\(dir):$PATH\")")
        } else if s.installed, s.path == micropodBin.appendingPathComponent("docker").path, !s.micropodBinOnPath,
            !s.userBinOnPath
        {
            notes.append(
                "neither \(userBin.path) nor \(micropodBin.path) is on PATH: add one "
                    + "(export PATH=\"\(micropodBin.path):$PATH\")")
        }
        return notes
    }

    /// `micropod-docker --version` → `29.0.0+micropod.0.14.7`.
    static func version(_ binary: URL, runner: any HVFCommandRunning, environment: [String: String]) -> String? {
        guard let result = try? runner.run(binary, ["--version"], environment: environment), result.status == 0 else {
            return nil
        }
        return parseVersion(result.stdout)
    }

    /// "Docker version 29.0.0+micropod.dev, build abc1234" → the version.
    static func parseVersion(_ output: String) -> String? {
        let line = output.split(separator: "\n").first.map(String.init) ?? ""
        let prefix = "Docker version "
        guard line.hasPrefix(prefix) else { return nil }
        let rest = line.dropFirst(prefix.count)
        return String(rest.split(separator: ",").first ?? rest)
    }

    /// The binary's code signature: valid (and, when the binary is
    /// Developer ID signed, by the same team as the CLI running this).
    public static func signature(_ binary: URL) -> String {
        var code: SecStaticCode?
        guard SecStaticCodeCreateWithPath(binary as CFURL, [], &code) == errSecSuccess, let code else {
            return "missing"
        }
        let flags = SecCSFlags(rawValue: kSecCSCheckAllArchitectures | kSecCSStrictValidate)
        guard SecStaticCodeCheckValidity(code, flags, nil) == errSecSuccess else { return "invalid" }
        if let team = teamIdentifier(code), let ours = teamIdentifier(path: CLIInstall.currentExecutable()),
            team != ours
        {
            return "wrong team"
        }
        return "valid"
    }

    static func teamIdentifier(_ code: SecStaticCode) -> String? {
        var info: CFDictionary?
        guard
            SecCodeCopySigningInformation(code, SecCSFlags(rawValue: kSecCSSigningInformation), &info) == errSecSuccess
        else { return nil }
        return (info as? [String: Any])?[kSecCodeInfoTeamIdentifier as String] as? String
    }

    static func teamIdentifier(path: URL) -> String? {
        var code: SecStaticCode?
        guard SecStaticCodeCreateWithPath(path as CFURL, [], &code) == errSecSuccess, let code else { return nil }
        return teamIdentifier(code)
    }
}
