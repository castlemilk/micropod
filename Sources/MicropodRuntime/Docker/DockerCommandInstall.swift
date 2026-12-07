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
/// It is `docker` on PATH by default once the binary serves run, build and
/// compose (`serves` in `status`; `defaultLinkCapabilities`). A binary
/// serving less is linked only into `~/.micropod/bin` unless `onPath` asks,
/// because a `docker` on PATH lets tools that check `command -v docker` or
/// `docker info` go on and then fail at the command it lacks.
/// - `~/.micropod/bin/docker` and `docker-compose` always. The directory
///   holds only Micropod's links; something there that is not Micropod's
///   is refused, never replaced.
/// - `~/.local/bin` (`MICROPOD_DOCKER_LINK_DIR`) as well, where the name is
///   free or already Micropod's. Another program's file or link there is
///   left alone, with a note naming it, unless `force`, which moves a file
///   aside to `<name>.pre-micropod.bak` and repoints a link.
/// - Another docker elsewhere is never touched: the notes say which docker
///   a shell with this PATH runs, what Micropod's hides, and the one
///   command that changes it.
///
/// What runs unasked (`setup --docker`, the app at launch, `update
/// replace`) calls `linkByDefault`. It links only while no other container
/// engine is installed (`engines`: Docker Desktop, OrbStack, …), because a
/// link must never hide another engine's working docker; a bare docker
/// client (Homebrew's formula, a binary in /usr/local/bin) does not count.
/// It links nothing after someone ran `uninstall` either: the record
/// remembers that until `install` is run again. `install`, typed by a
/// person, links whatever engines are installed: they asked.
/// `uninstall` removes only Micropod's links and restores nothing.
///
/// Trust: a CI job on a rig runs as the rig's user and can replace any of
/// these links or the user's files, a headless bundle under ~/.micropod
/// included. The binary's code signature is checked before anything runs
/// it: one that does not validate (or, for a Developer ID build, is not
/// the app's team's) is never run or linked, unless MICROPOD_DOCKER_BINARY
/// names it. `status` reports it, and a link Micropod made that now points
/// anywhere but a Micropod.app bundle's command with a valid signature (or
/// is gone), as `modified`; `install` puts the links back.
public struct DockerCommandInstall: Sendable {
    public static let binaryName = "micropod-docker"
    public static let linkNames = ["docker", "docker-compose"]
    /// `<micropod home>/docker-command.json`.
    public static let recordName = "docker-command.json"
    /// The app-bundle path of the binary.
    public static let bundledPath = "Contents/MacOS/micropod-docker"
    /// The binary's flag that prints the commands it serves (JSON).
    public static let servesFlag = "--micropod-serves"
    /// What the binary must serve before Micropod links it as `docker` on
    /// PATH without being asked (`install` without `onPath`,
    /// `linkByDefault`): with any of them missing, a tool that finds a
    /// `docker` goes on and fails there.
    public static let defaultLinkCapabilities = ["run", "build", "compose"]

    /// Whether a binary serving `serves` is linked onto PATH by default.
    public static func linksOnPathByDefault(serves: [String]) -> Bool {
        defaultLinkCapabilities.allSatisfy(serves.contains)
    }

    /// Whether this Micropod's docker command (when it may be run) serves
    /// enough to be linked onto PATH by default.
    public func linksOnPathByDefault() -> Bool {
        guard let binary = trustedBinary() else { return false }
        return Self.linksOnPathByDefault(serves: serves(binary))
    }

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
    /// Where another docker is looked for besides PATH; nil for the
    /// defaults (`defaultSearchDirectories`).
    let searchDirectories: [URL]?
    /// Where the engines' absolute install paths are looked for: `/`, or a
    /// directory standing in for it in tests.
    let systemRoot: URL

    public init(
        environment: [String: String], engineSocket: URL, current: URL = CLIInstall.currentExecutable(),
        runner: any HVFCommandRunning = HVFProcessRunner(timeout: .seconds(10)),
        signatureCheck: @escaping @Sendable (URL) -> String = DockerCommandInstall.signature,
        searchDirectories: [URL]? = nil, systemRoot: URL = URL(fileURLWithPath: "/")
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
        self.searchDirectories = searchDirectories
        self.systemRoot = systemRoot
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
        if let running = CLIInstall.kind(of: current).appBundle {
            let inRunning = running.appendingPathComponent(Self.bundledPath)
            if fm.isExecutableFile(atPath: inRunning.path) {
                if let same = stable.first(where: { Self.resolved($0) == Self.resolved(running) }) {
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

    static func resolved(_ url: URL) -> String { url.resolvingSymlinksInPath().standardizedFileURL.path }

    /// MICROPOD_DOCKER_BINARY names the binary (development and tests).
    var explicitBinary: Bool { !(environment["MICROPOD_DOCKER_BINARY"] ?? "").isEmpty }

    /// The binary may be run or linked: its code signature validates (and,
    /// for a Developer ID build, is the app's team's), or it was named
    /// explicitly. A binary found in a user-writable place (a headless
    /// bundle, beside the CLI) that fails this is never executed: a job
    /// running as the rig's user could have replaced it.
    func trusted(_ binary: URL, signature: String) -> Bool { explicitBinary || signature == "valid" }

    /// `binary()` when it may be run, else nil.
    public func trustedBinary() -> URL? {
        guard let binary = binary() else { return nil }
        return trusted(binary, signature: signatureCheck(binary)) ? binary : nil
    }

    /// A path whose link (or the file itself) is named `micropod-docker`.
    public static func isMicropodDocker(_ path: String) -> Bool {
        URL(fileURLWithPath: path).resolvingSymlinksInPath().lastPathComponent == binaryName
    }

    /// `<…>.app/Contents/MacOS/micropod-docker`, symlinks resolved.
    static func isBundled(_ url: URL) -> Bool {
        let parts = URL(fileURLWithPath: resolved(url)).pathComponents
        guard parts.count >= 4 else { return false }
        return parts[parts.count - 4].hasSuffix(".app") && parts[parts.count - 3] == "Contents"
            && parts[parts.count - 2] == "MacOS" && parts[parts.count - 1] == binaryName
    }

    /// Micropod's command: this install's binary, or a Micropod.app
    /// bundle's whose signature validates.
    func isGenuine(_ url: URL, binary: URL?) -> Bool {
        if let binary, Self.resolved(url) == Self.resolved(binary) { return true }
        return Self.isBundled(url) && signatureCheck(URL(fileURLWithPath: Self.resolved(url))) == "valid"
    }

    // MARK: Other dockers

    /// Where a docker CLI is installed besides PATH: the login PATH
    /// (`/etc/paths`, `/etc/paths.d`, which launchd jobs do not get) and the
    /// places Docker Desktop, Homebrew, OrbStack and Rancher Desktop put one.
    func defaultSearchDirectories() -> [URL] {
        var dirs: [String] = []
        let fm = FileManager.default
        for file in ["/etc/paths"]
            + ((try? fm.contentsOfDirectory(atPath: "/etc/paths.d"))?.sorted().map {
                "/etc/paths.d/\($0)"
            } ?? [])
        {
            guard let text = try? String(contentsOfFile: file, encoding: .utf8) else { continue }
            dirs += text.split(separator: "\n").map { $0.trimmingCharacters(in: .whitespaces) }.filter { !$0.isEmpty }
        }
        dirs += ["/usr/local/bin", "/opt/homebrew/bin"]
        dirs += [".docker/bin", ".orbstack/bin", ".rd/bin"].map { home.appendingPathComponent($0).path }
        return dirs.map { URL(fileURLWithPath: $0) }
    }

    var pathDirectories: [String] {
        (environment["PATH"] ?? "").split(separator: ":").map(String.init).filter { !$0.isEmpty }
    }

    /// Every working docker that is not Micropod's: PATH's in order, then
    /// the other places it may be; not the link directories' own entries
    /// (`links` reports those).
    func otherDockers(binary: URL?) -> [String] {
        let fm = FileManager.default
        let skip = Set([micropodBin, userBin].map { $0.standardizedFileURL.path })
        var seen = Set<String>()
        var found: [String] = []
        for dir in pathDirectories + (searchDirectories ?? defaultSearchDirectories()).map(\.path) {
            let standard = URL(fileURLWithPath: dir).standardizedFileURL.path
            guard !skip.contains(standard) else { continue }
            let candidate = URL(fileURLWithPath: standard).appendingPathComponent("docker")
            guard fm.isExecutableFile(atPath: candidate.path), !isGenuine(candidate, binary: binary) else { continue }
            let real = Self.resolved(candidate)
            guard seen.insert(real).inserted else { continue }
            found.append(candidate.path)
        }
        return found
    }

    // MARK: Other container engines

    /// A container engine with a docker of its own.
    public struct Engine: Sendable, Equatable {
        public var name: String
        /// Where it is installed: `/…` under the system root, `~/…` under the
        /// home directory. Being there on disk is enough; nothing is run.
        public var paths: [String]
        /// The app bundle its docker resolves into, wherever it is linked.
        public var bundle: String?
    }

    /// Every other engine that keeps Micropod's docker off PATH unasked.
    public static let engines: [Engine] = [
        Engine(
            name: "Docker Desktop",
            paths: ["/Applications/Docker.app", "~/Applications/Docker.app", "~/.docker/bin/docker"],
            bundle: "Docker.app"),
        Engine(
            name: "OrbStack", paths: ["/Applications/OrbStack.app", "~/Applications/OrbStack.app", "~/.orbstack/bin"],
            bundle: "OrbStack.app"),
        Engine(
            name: "Rancher Desktop",
            paths: ["/Applications/Rancher Desktop.app", "~/Applications/Rancher Desktop.app", "~/.rd/bin"],
            bundle: "Rancher Desktop.app"),
        // Colima runs dockerd in its own VM; it is installed by Homebrew,
        // and keeps its instances in ~/.colima.
        Engine(name: "Colima", paths: ["/opt/homebrew/bin/colima", "/usr/local/bin/colima", "~/.colima"], bundle: nil),
        // A podman machine is made by `podman machine init` (or Podman
        // Desktop); a podman CLI without one runs nothing.
        Engine(
            name: "Podman",
            paths: [
                "/Applications/Podman Desktop.app", "~/.config/containers/podman/machine",
                "~/.local/share/containers/podman/machine",
            ],
            bundle: nil),
    ]

    /// An engine found, and the path that shows it.
    public struct EngineFound: Codable, Sendable, Equatable {
        public var name: String
        public var path: String
    }

    /// The first other engine installed here: at one of its install paths,
    /// or a working docker on PATH (or in the usual places) that resolves
    /// into its app bundle. nil for none, and for a bare docker client
    /// (Homebrew's formula, a binary in /usr/local/bin). Nothing is run.
    public func otherEngine() -> EngineFound? {
        let fm = FileManager.default
        for engine in Self.engines {
            for path in engine.paths {
                let url =
                    path.hasPrefix("~/")
                    ? home.appendingPathComponent(String(path.dropFirst(2)))
                    : systemRoot.appendingPathComponent(String(path.dropFirst()))
                if fm.fileExists(atPath: url.path) { return EngineFound(name: engine.name, path: url.path) }
            }
        }
        for dir in pathDirectories + (searchDirectories ?? defaultSearchDirectories()).map(\.path) {
            let candidate = URL(fileURLWithPath: dir).appendingPathComponent("docker")
            guard fm.isExecutableFile(atPath: candidate.path) else { continue }
            let parts = URL(fileURLWithPath: Self.resolved(candidate)).pathComponents
            if let engine = Self.engines.first(where: { known in known.bundle.map { parts.contains($0) } ?? false }) {
                return EngineFound(name: engine.name, path: candidate.path)
            }
        }
        return nil
    }

    /// The one line that says another engine keeps `docker` on PATH, and
    /// how a person links Micropod's anyway.
    static func engineNote(_ engine: EngineFound) -> String {
        "\(engine.name) is installed (\(engine.path)), so setup, the app and updates leave `docker` on PATH to it: "
            + "`micropod docker cli install` links Micropod's anyway"
    }

    // MARK: Links

    public enum LinkState: String, Codable, Sendable, Equatable {
        /// A link to the binary this install uses.
        case ours
        /// A link to another Micropod.app bundle's command whose signature
        /// validates: Micropod's, repointed by `install`.
        case stale
        /// A link Micropod made that is now something else, or a link to a
        /// `micropod-docker` that is not a valid Micropod.app bundle's.
        case modified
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

    func link(_ url: URL, binary: URL?, recorded: Set<String>) -> Link {
        let fm = FileManager.default
        if let target = try? fm.destinationOfSymbolicLink(atPath: url.path) {
            let absolute = URL(fileURLWithPath: target, relativeTo: url.deletingLastPathComponent()).standardizedFileURL
            if let binary, absolute.path == binary.standardizedFileURL.path {
                return Link(path: url.path, state: .ours, target: target)
            }
            if Self.isBundled(absolute), signatureCheck(absolute) == "valid" {
                return Link(path: url.path, state: .stale, target: target)
            }
            if recorded.contains(url.path) || absolute.lastPathComponent == Self.binaryName {
                return Link(path: url.path, state: .modified, target: target)
            }
            return Link(path: url.path, state: .foreign, target: target)
        }
        var info = stat()
        guard lstat(url.path, &info) == 0 else { return Link(path: url.path, state: .absent, target: nil) }
        let what = info.st_mode & S_IFMT == S_IFDIR ? "a directory" : "a file"
        return Link(path: url.path, state: recorded.contains(url.path) ? .modified : .foreign, target: what)
    }

    func recordedLinks() -> Set<String> { Set((try? loadRecord())?.links ?? []) }

    /// Every link this install manages, as it is now.
    public func links(binary: URL?) -> [Link] {
        let recorded = recordedLinks()
        return [micropodBin, userBin].flatMap { dir in
            Self.linkNames.map { link(dir.appendingPathComponent($0), binary: binary, recorded: recorded) }
        }
    }

    /// What `install` did.
    public struct Outcome: Codable, Sendable, Equatable {
        public var actions: [String]
        public var notes: [String]
        /// The docker commands the linked binary serves.
        public var serves: [String]
    }

    /// `<home>/docker-command.json`: the links `install` made, or that
    /// someone removed them on purpose.
    public struct Record: Codable, Sendable, Equatable {
        public var binary: String
        public var links: [String]
        public var installedAt: Date
        /// When `uninstall` removed the links (none are left then):
        /// `linkByDefault` links nothing until `install` is run again.
        /// Absent in records from before it existed.
        public var removedAt: Date?
    }

    /// Someone removed Micropod's links on purpose (`uninstall`), and
    /// nobody ran `install` since.
    public var optedOut: Bool { (try? loadRecord())?.removedAt != nil }

    /// Links `docker` and `docker-compose` to the binary in
    /// `~/.micropod/bin`, and in the user link directory too when `onPath`
    /// (nil: when the binary serves `defaultLinkCapabilities`), whatever
    /// other engines are installed: a person asked for it.
    /// Idempotent; clears an earlier `uninstall`'s opt-out. Refuses,
    /// changing nothing, when the binary is missing or its code signature
    /// does not validate, or `~/.micropod/bin` holds something not
    /// Micropod's. `force` replaces what is not Micropod's in the user link
    /// directory.
    public func install(onPath requested: Bool? = nil, force: Bool = false) throws -> Outcome {
        guard let binary = binary() else {
            throw MicropodError.message(
                "failedPrecondition: this Micropod has no \(Self.binaryName) (a development build?): install the "
                    + "Micropod app, or set MICROPOD_DOCKER_BINARY to a built dockercli")
        }
        let signature = signatureCheck(binary)
        guard trusted(binary, signature: signature) else {
            throw MicropodError.message(
                "failedPrecondition: \(binary.path)'s code signature is \(signature): Micropod neither runs nor links "
                    + "it (something may have replaced it); reinstall Micropod")
        }
        return try makeLinks(binary, served: serves(binary), onPath: requested, force: force)
    }

    /// What runs without anyone asking: `micropod setup --docker` (the
    /// app's first run, `--headless`), the app at launch and `micropod
    /// update replace`. Links as `install` does by default, once the binary
    /// serves `defaultLinkCapabilities`, and never with `force`. Nothing
    /// after someone removed the links on purpose (`optedOut`): nil. Nothing
    /// while another engine is installed: an outcome with no actions and
    /// `engineNote` as its one note, for setup to show (the app and updates
    /// show only actions, so the line is not repeated at every launch).
    public func linkByDefault() throws -> Outcome? {
        guard !optedOut, let binary = trustedBinary() else { return nil }
        let served = serves(binary)
        guard Self.linksOnPathByDefault(serves: served) else { return nil }
        if let engine = otherEngine() {
            return Outcome(actions: [], notes: [Self.engineNote(engine)], serves: served)
        }
        return try makeLinks(binary, served: served, onPath: nil, force: false)
    }

    func makeLinks(_ binary: URL, served: [String], onPath requested: Bool?, force: Bool) throws -> Outcome {
        let onPath = requested ?? Self.linksOnPathByDefault(serves: served)
        let current = links(binary: binary)
        let blocked = current.filter {
            ($0.state == .foreign || ($0.state == .modified && !Self.isSymlink($0.path)))
                && $0.path.hasPrefix(micropodBin.path + "/")
        }
        if !blocked.isEmpty {
            throw MicropodError.message(
                "failedPrecondition: "
                    + blocked.map { "\($0.path) is not Micropod's (\($0.target ?? "?"))" }.joined(separator: "; ")
                    + ": \(micropodBin.path) holds only Micropod's links; move it away and run this again")
        }
        let directories = onPath ? [micropodBin, userBin] : [micropodBin]
        var actions: [String] = []
        var notes: [String] = []
        var made: [String] = []
        for entry in current {
            let url = URL(fileURLWithPath: entry.path)
            guard directories.contains(where: { url.deletingLastPathComponent().path == $0.path }) else {
                if entry.state == .ours || entry.state == .stale { made.append(entry.path) }
                continue
            }
            switch entry.state {
            case .ours:
                actions.append("\(entry.path) -> \(binary.path) (unchanged)")
                made.append(entry.path)
            case .absent:
                try FileManager.default.createDirectory(
                    at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
                try Self.createLink(at: url, to: binary)
                actions.append("\(entry.path) -> \(binary.path) (linked)")
                made.append(entry.path)
            case .stale:
                try Self.replaceLink(at: url, to: binary)
                actions.append("\(entry.path) -> \(binary.path) (repointed; it was \(entry.target ?? "?"))")
                made.append(entry.path)
            case .modified where Self.isSymlink(entry.path):
                try Self.replaceLink(at: url, to: binary)
                actions.append("\(entry.path) -> \(binary.path) (restored; it was \(entry.target ?? "?"))")
                made.append(entry.path)
            case .foreign, .modified:
                // The user link directory's only: ~/.micropod/bin's were
                // refused above.
                let what = Self.isSymlink(entry.path) ? "a link to \(entry.target ?? "?")" : entry.target ?? "?"
                let directory = Self.isDirectory(entry.path)
                if force, !directory {
                    if let replaced = try Self.takeOver(url, to: binary) {
                        actions.append("\(entry.path) -> \(binary.path) (\(replaced); it was \(what))")
                        made.append(entry.path)
                    } else {
                        notes.append(
                            "left \(entry.path) alone (\(what)): \(entry.path).pre-micropod.bak, where --force keeps "
                                + "it, is taken; move that away and run this again")
                    }
                } else {
                    notes.append(
                        "left \(entry.path) alone: it is not Micropod's (\(what))"
                            + (directory ? "" : "; `micropod docker cli install --force` replaces it"))
                }
            }
        }
        let previous = try? loadRecord()
        let record = Record(
            binary: binary.path, links: made,
            installedAt: previous?.removedAt == nil ? previous?.installedAt ?? Date() : Date())
        try saveRecord(record)
        notes += status(binary: binary, runBinary: false).notes
        return Outcome(actions: actions, notes: notes, serves: served)
    }

    /// Repoints the links that are Micropod's at `binary` (after the app
    /// moved); creates nothing and touches nothing else.
    @discardableResult
    public func refreshLinks() throws -> [String] {
        guard let binary = trustedBinary(), (try? loadRecord()) != nil else { return [] }
        var changed: [String] = []
        for entry in links(binary: binary) where entry.state == .stale {
            try Self.replaceLink(at: URL(fileURLWithPath: entry.path), to: binary)
            changed.append(entry.path)
        }
        return changed
    }

    /// Removes Micropod's links (to this install's binary, another
    /// Micropod bundle's, or one it recorded), and records that they were
    /// removed on purpose: `linkByDefault` (setup, the app, an update)
    /// links nothing until `install` is run again.
    public func uninstall() throws -> Outcome {
        var actions: [String] = []
        var notes: [String] = []
        for entry in links(binary: binary()) {
            switch entry.state {
            case .ours, .stale,
                .modified where Self.isSymlink(entry.path):
                guard unlink(entry.path) == 0 || errno == ENOENT else {
                    throw MicropodError.message("internal: unlink \(entry.path): \(String(cString: strerror(errno)))")
                }
                actions.append("removed \(entry.path)")
                let backup = entry.path + ".pre-micropod.bak"
                if FileManager.default.fileExists(atPath: backup) {
                    notes.append(
                        "\(backup) is what `install --force` replaced: `mv \(backup) \(entry.path)` restores it")
                }
            case .foreign, .modified:
                notes.append("left \(entry.path) alone: it is not Micropod's (\(entry.target ?? "?"))")
            case .absent:
                break
            }
        }
        let previous = try? loadRecord()
        try saveRecord(
            Record(
                binary: previous?.binary ?? binary()?.path ?? "", links: [],
                installedAt: previous?.installedAt ?? Date(), removedAt: previous?.removedAt ?? Date()))
        rmdir(micropodBin.path)  // only when empty
        if actions.isEmpty { actions.append("Micropod's docker command was not installed") }
        notes.append(
            "setup, the app and updates leave it unlinked until `micropod docker cli install` (\(recordURL.path))")
        return Outcome(actions: actions, notes: notes, serves: [])
    }

    static func isSymlink(_ path: String) -> Bool {
        var info = stat()
        return lstat(path, &info) == 0 && info.st_mode & S_IFMT == S_IFLNK
    }

    static func isDirectory(_ path: String) -> Bool {
        var info = stat()
        return lstat(path, &info) == 0 && info.st_mode & S_IFMT == S_IFDIR
    }

    /// `force` over another program's entry in the user link directory: a
    /// link is repointed; a file is kept as `<name>.pre-micropod.bak` (a
    /// hard link, so it is never copied or lost) and then replaced, both
    /// atomically. nil, changing nothing, when that name is taken.
    static func takeOver(_ url: URL, to target: URL) throws -> String? {
        if isSymlink(url.path) {
            try replaceLink(at: url, to: target)
            return "replaced"
        }
        let backup = url.path + ".pre-micropod.bak"
        guard Darwin.link(url.path, backup) == 0 else {
            if errno == EEXIST { return nil }
            throw MicropodError.message(
                "internal: keeping \(url.path) as \(backup): \(String(cString: strerror(errno)))")
        }
        try swapLink(at: url, to: target)
        return "replaced; it is kept as \(backup)"
    }

    /// A new link; a file that appeared since it was checked is left alone.
    static func createLink(at url: URL, to target: URL) throws {
        guard symlink(target.path, url.path) == 0 else {
            let reason =
                errno == EEXIST
                ? "something appeared there since it was checked; left alone" : String(cString: strerror(errno))
            throw MicropodError.message("failedPrecondition: linking \(url.path): \(reason)")
        }
    }

    /// Repoints an existing link, atomically; anything but a link there now
    /// is left alone.
    static func replaceLink(at url: URL, to target: URL) throws {
        var info = stat()
        guard lstat(url.path, &info) == 0, info.st_mode & S_IFMT == S_IFLNK else {
            throw MicropodError.message(
                "failedPrecondition: linking \(url.path): it is no longer a link; left alone")
        }
        try swapLink(at: url, to: target)
    }

    /// A link to `target` renamed over whatever is at `url`.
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
    /// `shadowedDocker`, `engine`, `endpoint`, `modified`, `serves`) and the
    /// details behind them.
    public struct Status: Codable, Sendable, Equatable {
        /// `~/.micropod/bin/docker` is Micropod's and its binary runs.
        public var installed: Bool
        /// The `docker` a caller with this PATH reaches when it is
        /// Micropod's, else `~/.micropod/bin/docker` when that is.
        public var path: String?
        /// `docker --version`'s version (`27.5.1+micropod.<release>`).
        public var version: String?
        /// The first `docker` on PATH is Micropod's.
        public var winsOnPath: Bool
        /// The `docker` on PATH that comes before Micropod's (or the only
        /// one, when Micropod's is not on PATH).
        public var otherDocker: String?
        /// A working docker that Micropod's links hide from a caller whose
        /// PATH lists their directory first (another later on this PATH,
        /// or installed in /usr/local/bin, /opt/homebrew/bin and the like).
        public var shadowedDocker: String?
        /// The machine's Docker socket, and as a docker host.
        public var engine: String
        public var endpoint: String
        /// A link Micropod made, or the binary, is not what it installed.
        public var modified: Bool
        /// The docker commands the binary serves (`run`, `build`, `compose`,
        /// …); every other docker command fails with "not supported yet".
        /// Empty when the binary cannot say.
        public var serves: [String]
        public var binary: String?
        /// The binary's code signature: `valid`, `invalid`, `wrong team`
        /// or `missing`. Only a valid one is run (`serves`, `version`), so
        /// trust `serves` only when this is `valid` and `modified` false.
        public var signature: String
        public var links: [Link]
        /// `~/.micropod/bin` and the user link directory are on PATH.
        public var micropodBinOnPath: Bool
        public var userBinOnPath: Bool
        /// Someone removed the links on purpose (`uninstall`): setup, the
        /// app and updates leave them unlinked until `install`. Encoded as
        /// false when unknown (a status from before the field).
        public var optedOut: Bool?
        /// The default is in force: what runs unasked (setup, the app,
        /// updates) links `docker` onto PATH here, because the binary
        /// serves run, build and compose, nobody opted out and no other
        /// engine is installed. False when the binary was not asked.
        /// Encoded as false when unknown.
        public var defaultOnPath: Bool?
        /// The other container engine that keeps the default off (`engines`).
        public var otherEngine: EngineFound?
        public var notes: [String]

        /// `path`, `version`, `otherDocker`, `shadowedDocker` and
        /// `otherEngine` are null, not absent, when there is none.
        public func encode(to encoder: any Encoder) throws {
            var c = encoder.container(keyedBy: CodingKeys.self)
            try c.encode(installed, forKey: .installed)
            try c.encode(path, forKey: .path)
            try c.encode(version, forKey: .version)
            try c.encode(winsOnPath, forKey: .winsOnPath)
            try c.encode(otherDocker, forKey: .otherDocker)
            try c.encode(shadowedDocker, forKey: .shadowedDocker)
            try c.encode(engine, forKey: .engine)
            try c.encode(endpoint, forKey: .endpoint)
            try c.encode(modified, forKey: .modified)
            try c.encode(serves, forKey: .serves)
            try c.encode(binary, forKey: .binary)
            try c.encode(signature, forKey: .signature)
            try c.encode(links, forKey: .links)
            try c.encode(micropodBinOnPath, forKey: .micropodBinOnPath)
            try c.encode(userBinOnPath, forKey: .userBinOnPath)
            try c.encode(optedOut ?? false, forKey: .optedOut)
            try c.encode(defaultOnPath ?? false, forKey: .defaultOnPath)
            try c.encode(otherEngine, forKey: .otherEngine)
            try c.encode(notes, forKey: .notes)
        }
    }

    /// The status; `runBinary` asks the binary for its version and what it
    /// serves.
    public func status(runBinary: Bool = true) -> Status {
        status(binary: binary(), runBinary: runBinary)
    }

    func status(binary: URL?, runBinary: Bool) -> Status {
        let links = links(binary: binary)
        func onPath(_ dir: URL) -> Bool {
            pathDirectories.contains {
                URL(fileURLWithPath: $0).standardizedFileURL.path == dir.standardizedFileURL.path
            }
        }
        var first: String?
        var ours: String?
        var before: Set<String> = []
        for dir in pathDirectories {
            let candidate = URL(fileURLWithPath: dir).appendingPathComponent("docker")
            guard FileManager.default.isExecutableFile(atPath: candidate.path) else { continue }
            if first == nil { first = candidate.path }
            if isGenuine(candidate, binary: binary) {
                if ours == nil { ours = candidate.path }
            } else if ours == nil {
                before.insert(Self.resolved(candidate))
            }
        }
        let other = first != ours ? first : nil
        let main = links.first { $0.path == micropodBin.appendingPathComponent("docker").path }
        let signature = binary.map(signatureCheck) ?? "missing"
        let recorded = recordedLinks()
        let changed = links.filter {
            $0.state == .modified || (recorded.contains($0.path) && $0.state == .absent)
        }
        // The signature first: an untrusted binary is never run.
        let trustworthy = binary.map { trusted($0, signature: signature) } ?? false
        var version: String?
        var served: [String] = []
        if runBinary, let binary, trustworthy {
            if main?.state == .ours { version = Self.version(binary, runner: runner, environment: environment) }
            served = serves(binary)
        }
        let installed = main?.state == .ours && trustworthy && (!runBinary || version != nil)
        let path = ours ?? (installed ? micropodBin.appendingPathComponent("docker").path : nil)
        // What Micropod's links hide: any other working docker, except one
        // that already comes before Micropod's on this PATH.
        let anyLinked = links.contains { $0.state == .ours || $0.state == .stale }
        let shadowed =
            anyLinked
            ? otherDockers(binary: binary).first {
                ours == nil || !before.contains(Self.resolved(URL(fileURLWithPath: $0)))
            }
            : nil
        let removed = optedOut
        let blocking = otherEngine()
        var status = Status(
            installed: installed, path: path, version: version, winsOnPath: first != nil && first == ours,
            otherDocker: other, shadowedDocker: shadowed, engine: engineSocket.path,
            endpoint: "unix://" + engineSocket.path,
            modified: !changed.isEmpty || (binary != nil && signature != "valid"), serves: served,
            binary: binary?.path,
            signature: signature, links: links, micropodBinOnPath: onPath(micropodBin), userBinOnPath: onPath(userBin),
            optedOut: removed,
            defaultOnPath: Self.linksOnPathByDefault(serves: served) && !removed && blocking == nil,
            otherEngine: blocking, notes: [])
        status.notes = notes(status, changed: changed, recorded: recorded)
        return status
    }

    func notes(_ s: Status, changed: [Link], recorded: Set<String>) -> [String] {
        var notes: [String] = []
        guard s.binary != nil else {
            return ["this Micropod has no \(Self.binaryName) (a development build?): install the Micropod app"]
        }
        if !s.installed, recorded.isEmpty {
            notes.append(
                s.optedOut == true
                    ? "Micropod's docker command was removed on purpose (`micropod docker cli uninstall`): setup, the "
                        + "app and updates leave it unlinked; `micropod docker cli install` links it again"
                    : "Micropod's docker command is not installed: `micropod docker cli install` links it")
        }
        for link in changed {
            notes.append(
                "\(link.path) was Micropod's and is now \(link.target ?? "gone") (something changed it after install; "
                    + "a job on this rig runs as you and can): `micropod docker cli install` restores it")
        }
        for link in s.links where link.state == .stale {
            notes.append(
                "\(link.path) points at another Micropod's docker (\(link.target ?? "?")): "
                    + "`micropod docker cli install` repoints it")
        }
        if s.signature != "valid" {
            notes.append(
                "\(s.binary ?? Self.binaryName)'s code signature is \(s.signature)"
                    + (explicitBinary ? " (MICROPOD_DOCKER_BINARY names it, so it was run)" : ": it was not run")
                    + "; reinstall Micropod")
        }
        if let shadowed = s.shadowedDocker {
            notes.append(
                "\(shadowed) is a working docker that Micropod's `docker` hides from callers whose PATH lists "
                    + "\(s.userBinOnPath ? userBin.path : micropodBin.path) first; `micropod docker cli uninstall` "
                    + "removes Micropod's links")
        }
        let onPathLink = userBin.appendingPathComponent("docker").path
        if let engine = s.otherEngine, s.optedOut != true,
            !s.links.contains(where: { $0.path == onPathLink && $0.state == .ours })
        {
            notes.append(Self.engineNote(engine))
        }
        if let line = pathNote(s) { notes.append(line) }
        return notes
    }

    /// When a shell with this PATH does not run Micropod's `docker` though
    /// it is linked: one line naming the docker it runs and the one command
    /// that changes that. Nothing here edits a shell profile or removes
    /// another docker.
    func pathNote(_ s: Status) -> String? {
        guard s.installed, !s.winsOnPath else { return nil }
        let onPathLink = userBin.appendingPathComponent("docker").path
        guard s.links.contains(where: { $0.path == onPathLink && $0.state == .ours }) else {
            // Not linked on PATH (left alone, or not asked for).
            return s.otherDocker.map { "\($0) comes first on PATH, so `docker` here is not Micropod's" }
        }
        let export = "`export PATH=\"\(Self.shellPath(userBin, home: home)):$PATH\"` in your shell profile"
        guard let other = s.otherDocker else {
            return "\(userBin.path) is not on this PATH, so a shell here runs no docker: \(export) makes it Micropod's"
        }
        if s.userBinOnPath, let formula = Self.homebrewFormula(other) {
            return "a shell here runs \(other) (Homebrew's \(formula)), which comes before \(userBin.path) on PATH: "
                + "`brew uninstall \(formula)` makes `docker` Micropod's"
        }
        return "a shell here runs \(other), not Micropod's ("
            + (s.userBinOnPath ? "it comes before \(userBin.path) on PATH" : "\(userBin.path) is not on this PATH")
            + "): \(export) makes `docker` Micropod's"
    }

    /// The Homebrew formula a docker comes from: `/opt/homebrew/bin/docker`
    /// links to `…/Cellar/docker/<version>/bin/docker`. nil for any other.
    static func homebrewFormula(_ path: String) -> String? {
        let parts = URL(fileURLWithPath: resolved(URL(fileURLWithPath: path))).pathComponents
        guard let index = parts.firstIndex(of: "Cellar"), index + 1 < parts.count else { return nil }
        return parts[index + 1]
    }

    /// `dir` as a shell profile writes it: `$HOME/.local/bin`.
    static func shellPath(_ dir: URL, home: URL) -> String {
        let path = dir.standardizedFileURL.path
        let prefix = home.standardizedFileURL.path + "/"
        return path.hasPrefix(prefix) ? "$HOME/" + String(path.dropFirst(prefix.count)) : path
    }

    /// `micropod-docker --version` → `27.5.1+micropod.0.15.0`.
    static func version(_ binary: URL, runner: any HVFCommandRunning, environment: [String: String]) -> String? {
        guard let result = try? runner.run(binary, ["--version"], environment: environment), result.status == 0 else {
            return nil
        }
        return parseVersion(result.stdout)
    }

    /// "Docker version 27.5.1+micropod.dev, build abc1234" → the version.
    static func parseVersion(_ output: String) -> String? {
        let line = output.split(separator: "\n").first.map(String.init) ?? ""
        let prefix = "Docker version "
        guard line.hasPrefix(prefix) else { return nil }
        let rest = line.dropFirst(prefix.count)
        return String(rest.split(separator: ",").first ?? rest)
    }

    /// The docker commands the binary serves (`--micropod-serves`); empty
    /// when it cannot say.
    func serves(_ binary: URL) -> [String] {
        guard let result = try? runner.run(binary, [Self.servesFlag], environment: environment), result.status == 0,
            let list = try? JSONDecoder().decode([String].self, from: Data(result.stdout.utf8))
        else { return [] }
        return list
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
