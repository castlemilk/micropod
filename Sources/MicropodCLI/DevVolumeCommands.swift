import Darwin
import Foundation

enum DevVolumeCommands {
    static let help = """
        micropod storage dev-volume plan|create [--projects <dir>] [cache options] [--engine]
            [--container diskN] [--encrypted|--unencrypted] [--state-dir <dir>]
        micropod storage dev-volume add [cache options] [--engine [--encrypted]] [--state-dir <dir>]
        Cache options: --npm-cache <dir> --go-mod-cache <dir> --go-build-cache <dir> --pnpm-store <dir>
        micropod storage dev-volume migrate|restore [--dry-run] [--state-dir <dir>]
        micropod storage dev-volume share [--tree <name>] [--dry-run] [--state-dir <dir>]
        micropod storage dev-volume status|mount|remount|repair [--state-dir <dir>]

        Select any of --projects, the cache options and --engine, at least one.
        create provisions an encrypted APFS volume by default. macOS prompts for its passphrase,
        and after a restart the volume stays locked until mount unlocks it. Pass --unencrypted
        for a machine that must come back unattended. With --engine, or on a Cuttlefish rig,
        choose --encrypted or --unencrypted explicitly.
        migrate checks for open files, verifies a copy, then swaps in a link at the original path.
        --engine also moves Micropod's runtime data with `micropod storage set`. Stop the hvf
        machine first. Its open disk images log no file events, so move them to free space,
        not to reduce event load.
        restore brings the current volume contents back, including edits made after migration.
        share registers a migrated tree (projects by default) as an engine share. Containers then
        bind it by its path on the volume after the next machine restart.
        add enrolls existing shared stores or the engine data. Run migrate to move them.
        add-caches is another name for add.
        --dry-run prints the steps and changes nothing.
        Each migrated directory retains an original backup next to its old path.
        """

    struct Arguments {
        let action: String
        let projects: String?
        static let cacheOptions = ["pnpm-store", "npm-cache", "go-mod-cache", "go-build-cache"]
        static let aliases = ["add-caches": "add"]
        let cachePaths: [String: String]
        let container: String?
        let unencrypted: Bool
        /// --encrypted or --unencrypted was given.
        let encryptionChosen: Bool
        let engine: Bool
        let dryRun: Bool
        let tree: String?
        let state: String

        static let encryptionChoice =
            "Choose --encrypted or --unencrypted for a volume that holds the engine's data or a rig's trees: "
            + "an encrypted volume stays locked after every restart until someone types its passphrase, so the "
            + "engine cannot start unattended; an unencrypted one is protected by the Mac's hardware keys, not "
            + "the login password."

        /// A Cuttlefish rig keeps its configuration in `~/.cuttlefish/rig.conf`.
        static func isCuttlefishRig() -> Bool {
            FileManager.default.fileExists(atPath: NSHomeDirectory() + "/.cuttlefish/rig.conf")
        }

        init(_ args: [String], isRig: Bool = Arguments.isCuttlefishRig()) throws {
            let first = args.first ?? "status"
            action = Self.aliases[first] ?? first
            var values: [String: String] = [:]
            var flags = Set<String>()
            var cursor = args.dropFirst().makeIterator()
            let provisioning = ["plan", "create"].contains(action)
            var allowed = ["--state-dir"]
            var allowedFlags: [String] = []
            if provisioning {
                allowed += ["--projects", "--container"]
                allowedFlags += ["--unencrypted", "--encrypted"]
            }
            if provisioning || action == "add" {
                allowed += Self.cacheOptions.map { "--" + $0 }
                allowedFlags.append("--engine")
            }
            // add --engine on an encrypted volume needs the same explicit choice.
            if action == "add" { allowedFlags.append("--encrypted") }
            if ["migrate", "restore", "share"].contains(action) { allowedFlags.append("--dry-run") }
            if action == "share" { allowed.append("--tree") }
            while let key = cursor.next() {
                if allowedFlags.contains(key) {
                    guard flags.insert(key).inserted else { throw DevVolumeError("Invalid option \(key)\n\(help)") }
                    continue
                }
                guard allowed.contains(key), values[key] == nil, let value = cursor.next(), !value.hasPrefix("-"),
                    !value.isEmpty
                else { throw DevVolumeError("Invalid option \(key)\n\(help)") }
                values[key] = value
            }
            projects = values["--projects"]
            cachePaths = Dictionary(
                uniqueKeysWithValues: Self.cacheOptions.compactMap { name in
                    values["--" + name].map { (name, $0) }
                })
            engine = flags.contains("--engine")
            dryRun = flags.contains("--dry-run")
            tree = values["--tree"]
            if action == "add" && cachePaths.isEmpty && !engine {
                throw DevVolumeError("Supply at least one cache option or --engine")
            }
            container = values["--container"]
            unencrypted = flags.contains("--unencrypted")
            encryptionChosen = unencrypted || flags.contains("--encrypted")
            if unencrypted && flags.contains("--encrypted") {
                throw DevVolumeError("Choose one of --encrypted and --unencrypted")
            }
            state = DevVolumeMigration.physical(values["--state-dir"] ?? NSHomeDirectory() + "/.micropod/dev-volume")
            if provisioning && projects == nil && cachePaths.isEmpty && !engine {
                throw DevVolumeError("Supply --projects <directory>, a cache option or --engine\n\(help)")
            }
            if provisioning && (engine || isRig) && !encryptionChosen {
                throw DevVolumeError(Self.encryptionChoice)
            }
        }

        func requestedPath(_ value: String) -> String {
            let url = URL(fileURLWithPath: (value as NSString).expandingTildeInPath).standardizedFileURL
            // Resolve parent aliases such as /tmp, retaining the identity of a migrated leaf.
            return (DevVolumeMigration.physical(url.deletingLastPathComponent().path) as NSString)
                .appendingPathComponent(url.lastPathComponent)
        }

        func selectedTrees() throws -> [DevVolume.Tree] {
            var trees: [DevVolume.Tree] = []
            if let projects {
                let first = DevVolume.Tree(name: "projects", source: requestedPath(projects))
                try DevVolumeMigration.validateSource(first.source, state: state)
                trees.append(first)
            }
            return trees + (try newCacheTrees(existing: trees, volume: nil))
        }

        func newCacheTrees(existing: [DevVolume.Tree], volume: DevVolume?) throws -> [DevVolume.Tree] {
            let contains = DevVolumeMigration.contains
            var candidates: [DevVolume.Tree] = []
            for name in Self.cacheOptions {
                guard let value = cachePaths[name] else { continue }
                let path = requestedPath(value)
                var source = path
                if let volume {
                    for tree in existing {
                        let destination = volume.destination(tree)
                        if contains(destination, path) {
                            source = tree.source + String(path.dropFirst(destination.count))
                        }
                    }
                    guard !contains(volume.mount, source),
                        !existing.contains(where: { contains($0.backup, source) || contains(source, $0.backup) })
                    else { throw DevVolumeError("Select the original cache path outside the volume and backups") }
                }
                if let prior = existing.first(where: { $0.name == name }), prior.source != source {
                    throw DevVolumeError("The requested \(name) differs from its recorded directory \(prior.source)")
                }
                if existing.contains(where: { $0.source == source }) { continue }
                try DevVolumeMigration.validateSource(path, state: state)
                if existing.contains(where: { contains($0.source, source) }) { continue }
                guard !existing.contains(where: { contains(source, $0.source) }) else {
                    throw DevVolumeError("The cache \(source) would enclose an already selected directory")
                }
                if !candidates.contains(where: { $0.source == source }) {
                    candidates.append(DevVolume.Tree(name: name, source: source))
                }
            }
            // Each physical directory is migrated once, including a store nested below another selected store.
            return candidates.filter { child in
                !candidates.contains { $0.source != child.source && contains($0.source, child.source) }
            }
        }
    }

    /// Why `add --engine` must not enroll the engine's data on `volume`, or
    /// nil. An encrypted volume stays locked after every restart until someone
    /// types its passphrase, so the engine would not start unattended: that
    /// takes an explicit --encrypted.
    static func engineRefusal(_ volume: DevVolume, _ opt: Arguments) -> String? {
        guard opt.engine, volume.engine != true, volume.encrypted, !opt.encryptionChosen else { return nil }
        return "This volume is encrypted. After every restart it stays locked until someone types its passphrase, "
            + "so the engine will not start unattended. Pass --encrypted to enroll the engine's data anyway, or "
            + "keep it on the internal disk."
    }

    /// Free space on the APFS container that holds the home directory. A new
    /// volume in the same container draws on the same space.
    static func freeBytes() -> Int64? {
        let values = try? URL(fileURLWithPath: NSHomeDirectory()).resourceValues(forKeys: [.volumeAvailableCapacityKey])
        return values?.volumeAvailableCapacity.map(Int64.init)
    }

    /// What `plan` reports: the selection, and what it costs to carry out.
    static func planReport(_ opt: Arguments, trees: [DevVolume.Tree], state: String, free: Int64?)
        -> ([String: Any], [String])
    {
        var body: [String: Any] = [
            "sources": trees.map(\.source), "trees": trees.map { ["name": $0.name, "source": $0.source] },
            "encrypted": !opt.unencrypted, "engine": opt.engine, "stateDirectory": state,
            "persistentFSEvents": false, "spotlightIndexing": false,
        ]
        if let free { body["freeBytes"] = free }
        var lines = trees.map { "\($0.name)  \($0.source)" }
        if opt.engine {
            lines.append(
                "engine  Micropod runtime data, moved with `micropod storage set` while the hvf machine is stopped")
        }
        lines += [
            "Volume encryption  \(opt.unencrypted ? "off" : "on: locked after each restart until mount unlocks it")",
            "State  \(state)",
        ]
        if let free {
            lines.append("Free in the container  \(ByteCountFormatter.string(fromByteCount: free, countStyle: .file))")
        }
        lines += [
            "Existing copies stay in place until migrate.",
            "Each tree needs its own size free while it is copied. Its original stays next to its old path afterwards.",
        ]
        if trees.contains(where: { $0.name == "projects" }) {
            lines.append("After migrate, share lets containers bind projects by their path on the volume.")
        }
        return (body, lines)
    }

    /// What `migrate` or `restore` would do, without doing it.
    static func dryRunReport(
        _ volume: DevVolume, migrating: Bool, pending: [DevVolume.Tree], engine: [String]?
    ) -> ([String: Any], [String]) {
        var trees: [[String: Any]] = []
        var lines: [String] = []
        for tree in pending {
            let destination = volume.destination(tree)
            trees.append([
                "name": tree.name, "source": tree.source, "destination": destination, "backup": tree.backup,
            ])
            if migrating {
                lines.append("copy \(tree.source) to \(destination), verify it, link \(tree.source) to it")
                lines.append("  keep the original at \(tree.backup)")
            } else {
                lines.append("copy \(destination) back, verify it, put it in place at \(tree.source)")
            }
        }
        if !pending.isEmpty {
            let paths = pending.map { migrating ? $0.source : volume.destination($0) }
            lines.append("close every process using \(paths.joined(separator: ", ")) (checked with sudo lsof +D)")
        }
        if let engine {
            lines.append(
                "stop the hvf machine (`micropod machine stop`), then run `micropod \(engine.joined(separator: " "))`")
        }
        if lines.isEmpty { lines.append("Nothing to \(migrating ? "migrate" : "restore").") }
        var body: [String: Any] = ["dryRun": true, "action": migrating ? "migrate" : "restore", "trees": trees]
        if let engine {
            body["engine"] = ["command": ["micropod"] + engine, "machineMustBeStopped": true] as [String: Any]
        }
        return (body, lines)
    }

    static func run(_ args: [String], json: Bool) throws {
        if args.first == "_initialize" {
            try DevVolume.initializeVolume(Array(args.dropFirst()))
            return
        }
        if let first = args.first, ["help", "--help", "-h"].contains(first) {
            print(help)
            return
        }
        let opt = try Arguments(args)
        let fm = FileManager.default
        let state = URL(fileURLWithPath: opt.state, isDirectory: true)
        let record = state.appendingPathComponent("volume.json")
        func save(_ volume: DevVolume) throws {
            try JSONEncoder().encode(volume).write(to: record, options: .atomic)
        }
        func load() throws -> DevVolume {
            guard try DevVolumeMigration.kind(record.path) == S_IFREG else {
                throw DevVolumeError("No volume record at \(record.path). Use plan or create.")
            }
            return try JSONDecoder().decode(DevVolume.self, from: Data(contentsOf: record))
        }
        func emit(_ body: [String: Any], _ lines: [String]) throws {
            if json {
                let data = try JSONSerialization.data(withJSONObject: body, options: [.prettyPrinted, .sortedKeys])
                print(String(decoding: data, as: UTF8.self))
            } else {
                print(lines.joined(separator: "\n"))
            }
        }
        if opt.action == "plan" {
            let trees = try opt.selectedTrees()
            let (body, lines) = planReport(opt, trees: trees, state: state.path, free: freeBytes())
            try emit(body, lines)
            return
        }
        guard
            ["create", "add", "status", "migrate", "restore", "remount", "mount", "repair", "share"].contains(
                opt.action)
        else {
            throw DevVolumeError(help)
        }
        guard getuid() != 0 else {
            throw DevVolumeError("Run this command as your login user. create will request admin access.")
        }
        if opt.action == "status", try DevVolumeMigration.kind(record.path) == nil {
            try emit(["configured": false], ["No development volume configured."])
            return
        }
        if opt.action == "create", try DevVolumeMigration.kind(record.path) == nil { _ = try opt.selectedTrees() }
        if opt.action != "create", !fm.fileExists(atPath: state.path) {
            throw DevVolumeError("No development volume configured")
        }
        try fm.createDirectory(at: state, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        var meta = stat()
        guard lstat(state.path, &meta) == 0, meta.st_mode & S_IFMT == S_IFDIR, meta.st_uid == getuid(),
            meta.st_mode & 0o077 == 0
        else { throw DevVolumeError("Use a private user-owned state directory with mode 0700") }
        let lock = open(state.appendingPathComponent("lock").path, O_CREAT | O_RDWR | O_NOFOLLOW | O_CLOEXEC, 0o600)
        guard lock >= 0 else { throw DevVolumeError("Cannot open the development volume lock") }
        defer { close(lock) }
        guard flock(lock, LOCK_EX | LOCK_NB) == 0 else {
            throw DevVolumeError("Another volume operation is in progress")
        }

        var volume: DevVolume
        if opt.action == "create", try DevVolumeMigration.kind(record.path) == nil {
            let trees = try opt.selectedTrees()
            let container = try DevVolume.container(device: opt.container)
            guard let id = (container["APFSContainerUUID"] as? String).flatMap(UUID.init(uuidString:)) else {
                throw DevVolumeError("No APFS container UUID")
            }
            // Match the filesystem the data comes from. Engine data lives in the home directory.
            let reference = trees.first?.source ?? DevVolumeMigration.physical(NSHomeDirectory())
            let sensitivity = try URL(fileURLWithPath: reference).resourceValues(forKeys: [
                .volumeSupportsCaseSensitiveNamesKey
            ]).volumeSupportsCaseSensitiveNames
            volume = DevVolume(
                token: UUID(), containerID: id, encrypted: !opt.unencrypted, caseSensitive: sensitivity == true,
                trees: trees, engine: opt.engine ? true : nil)
            try save(volume)
        } else {
            volume = try load()
        }

        switch opt.action {
        case "create":
            // Validate repeat invocations even after the recorded paths became links.
            let recordedProjects = volume.trees.first { $0.name == "projects" }?.source
            guard opt.projects.map(opt.requestedPath) == recordedProjects, volume.encrypted == !opt.unencrypted else {
                throw DevVolumeError("The existing record describes a different development volume")
            }
            guard try opt.newCacheTrees(existing: volume.trees, volume: volume).isEmpty,
                !opt.engine || volume.engine == true
            else {
                throw DevVolumeError("Use add to enroll additional stores or the engine data on the existing volume")
            }
            if let selected = opt.container {
                guard let cid = try DevVolume.container(device: selected)["APFSContainerUUID"] as? String,
                    UUID(uuidString: cid) == volume.containerID
                else { throw DevVolumeError("APFS container differs from the recorded container") }
            }
            try volume.provision()
            try save(volume)
            fallthrough
        case "repair":
            try volume.mountVolume()
            guard let exe = Bundle.main.executableURL?.resolvingSymlinksInPath().path, let uuid = volume.volumeID else {
                throw DevVolumeError("Missing executable or volume identity")
            }
            try DevTool.interact(
                DevTool.sudo, [exe, "storage", "dev-volume", "_initialize", uuid.uuidString, volume.token.uuidString])
            if !volume.initialized {
                try volume.mountVolume(remount: true)
                volume.initialized = true
                try save(volume)
            }
        case "add":
            if let refusal = engineRefusal(volume, opt) { throw DevVolumeError(refusal) }
            let additions = try opt.newCacheTrees(existing: volume.trees, volume: volume)
            var changed = false
            if !additions.isEmpty {
                volume.trees += additions
                changed = true
            }
            if opt.engine && volume.engine != true {
                volume.engine = true
                changed = true
            }
            if changed { try save(volume) }
        case "mount", "remount": try volume.mountVolume(remount: opt.action == "remount")
        case "migrate", "restore":
            guard volume.initialized else { throw DevVolumeError("Volume setup is incomplete. Repeat create.") }
            _ = try volume.diskInfo(requireMount: true)
            let migrating = opt.action == "migrate"
            try DevVolumeMigration.sameDevice(volume.payload, volume.mount)
            for tree in volume.trees {
                let target = volume.destination(tree)
                if DevVolumeMigration.link(tree.source) == target {
                    try DevVolumeMigration.sameDevice(target, volume.payload)
                    guard try DevVolumeMigration.kind(tree.backup) == S_IFDIR else {
                        throw DevVolumeError("The original backup is missing at \(tree.backup)")
                    }
                } else {
                    try DevVolumeMigration.validateSource(tree.source, state: state.path)
                }
            }
            let pending = volume.trees.filter {
                let linked = DevVolumeMigration.link($0.source) == volume.destination($0)
                return migrating != linked
            }
            let engine = DevVolumeEngine.step(volume, migrating: migrating)
            if opt.dryRun {
                let (body, lines) = dryRunReport(volume, migrating: migrating, pending: pending, engine: engine)
                try emit(body, lines)
                return
            }
            if engine != nil && DevVolumeEngine.machineRunning() {
                throw DevVolumeError(
                    "The hvf machine is running and holds its disk images open. Stop it with `micropod machine stop` "
                        + "(running containers stop), then repeat \(opt.action).")
            }
            if !pending.isEmpty {
                try DevVolumeMigration.quiescent(
                    volume.trees.map {
                        let target = volume.destination($0)
                        return DevVolumeMigration.link($0.source) == target ? target : $0.source
                    })
                var links = DevVolumeMigration.FileLinks()
                for index in volume.trees.indices {
                    var tree = volume.trees[index]
                    if migrating {
                        if try DevVolumeMigration.kind(tree.source) == S_IFDIR,
                            try DevVolumeMigration.kind(volume.destination(tree)) != nil
                        {
                            tree.generation = UUID()
                            volume.trees[index] = tree
                            try save(volume)
                        }
                        try DevVolumeMigration.migrate(tree, volume: volume, state: state.path, links: &links)
                    } else {
                        try DevVolumeMigration.restore(tree, volume: volume, links: &links)
                    }
                }
            }
            if let engine {
                try DevTool.interact(try DevVolumeEngine.executable(), engine)
            }
        case "share":
            guard volume.initialized else { throw DevVolumeError("Volume setup is incomplete. Repeat create.") }
            _ = try volume.diskInfo(requireMount: true)
            let name = opt.tree ?? "projects"
            guard let tree = volume.trees.first(where: { $0.name == name }) else {
                throw DevVolumeError("No recorded tree named \(name)")
            }
            let target = volume.destination(tree)
            guard DevVolumeMigration.link(tree.source) == target else {
                throw DevVolumeError("Migrate \(tree.source) before sharing it")
            }
            let arguments = DevVolumeEngine.shareArguments(tree, volume: volume)
            let notes = [
                "Containers bind it by its path on the volume, \(target)/<dir>.",
                "The engine refuses a bind spelled through the link (\(tree.source)/<dir>): the link leaves the home workspace.",
            ]
            var body: [String: Any] = [
                "tree": name, "share": DevVolumeEngine.shareName(name), "hostPath": target,
                "command": ["micropod"] + arguments.dropFirst(),
            ]
            if opt.dryRun {
                body["dryRun"] = true
                try emit(body, ["would run: micropod " + arguments.dropFirst().joined(separator: " ")] + notes)
                return
            }
            let reply = try DevTool.capture(try DevVolumeEngine.executable(), arguments)
            guard reply.code == 0 else {
                throw DevVolumeError("Registering the share failed. \(reply.error)")
            }
            let answer = (try? JSONSerialization.jsonObject(with: reply.data)) as? [String: Any]
            let restart = answer?["restartRequired"] as? Bool ?? false
            body["restartRequired"] = restart
            let restartNote =
                restart
                ? "Run `micropod machine restart` once to attach it. Running containers stop."
                : "The machine attaches it when it next starts."
            try emit(body, ["Registered \(DevVolumeEngine.shareName(name)) for \(target)", restartNote] + notes)
            return
        default: break
        }
        if volume.volumeID == nil {
            try emit(
                ["configured": true, "initialized": false, "phase": "creation-pending"],
                ["Volume creation is pending. Repeat create with the same options."])
            return
        }
        let info = try volume.diskInfo(requireMount: false)
        let mounted = info["MountPoint"] as? String == volume.mount
        let spot = mounted ? try DevTool.capture(DevTool.mdutil, ["-s", volume.mount]) : nil
        let observed = spot.map { ($0.output + $0.error).trimmingCharacters(in: .whitespacesAndNewlines) } ?? "offline"
        let trees: [[String: Any]] = volume.trees.map { tree in
            let target = volume.destination(tree)
            return [
                "name": tree.name, "source": tree.source, "destination": target, "backup": tree.backup,
                "linked": DevVolumeMigration.link(tree.source) == target,
            ]
        }
        var body: [String: Any] = [
            "configured": true, "initialized": volume.initialized, "volumeUUID": volume.volumeID?.uuidString ?? "",
            "mount": volume.mount, "mounted": mounted, "payload": volume.payload, "spotlight": observed,
            "persistentLogMarker": mounted && fm.fileExists(atPath: volume.mount + "/.fseventsd/no_log")
                ? "present" : "unverified",
            "trees": trees,
        ]
        var lines =
            ["Development volume  \(volume.mount)  \(mounted ? "mounted" : "offline")", observed]
            + volume.trees.map {
                "\($0.source)  \(DevVolumeMigration.link($0.source) == volume.destination($0) ? "on volume" : "original path")"
            }
        if volume.engine == true {
            let relocated = DevVolumeEngine.relocated(volume)
            let locked = info["Locked"] as? Bool == true
            let unavailable = relocated && (!mounted || locked)
            body["engine"] = [
                "root": DevVolumeEngine.root(volume), "relocated": relocated, "available": !unavailable,
            ]
            lines.append("Micropod runtime data  \(relocated ? "on volume" : "internal disk")")
            if unavailable {
                lines.append(DevVolumeEngine.unavailableNote(locked: locked))
            }
        }
        try emit(body, lines)
    }
}
