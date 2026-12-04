import Darwin
import Foundation
import MachO
import MicropodBuildInfo
import MicropodCore
import MicropodRuntimeHostKit

/// `sudo micropod runtime install-authority`: the one administrator step.
/// It installs the root helper as a classic LaunchDaemon whose plist and
/// program only root can write, and migrates an existing SMAppService
/// install without ever leaving zero or two helpers able to serve
/// (``RuntimeAuthorityInstaller``). See docs/runtime-component-update.md.
/// Only Micropod's dedicated Apple runtime needs it: a Mac that runs its
/// containers on the Micropod engine never does, and is told so
/// (``DedicatedRuntimeUse``).
///
/// Its trust anchor is the binary the administrator runs under sudo: the
/// release's own CLI, copied by root into a root-only directory and checked
/// there (``safeCommand(version:cli:app:)``). Running as root, it refuses
/// unless its own executable is Micropod's Developer ID CLI on a path only
/// root can change (root-owned to `/`, no group or other write, no ACL, no
/// symbolic link), and unless the setup app matches the release's signed
/// manifest. It prints exactly what it installs and then installs it:
/// running it as root is the consent, and no one types a hash. `--confirm`
/// is an optional pin on the CDHash (``confirmPins(_:cdhash:)``).
///
/// Why a refused launch path is not re-executed from a copy the command
/// makes itself: code that runs as root from a path a non-root process can
/// change cannot vouch for itself. `/Applications` is writable by the admin
/// group, so any admin-group process (another administrator's session, a CI
/// job under one) can replace the CLI inside Micropod.app before sudo runs
/// it, and a copy in a home directory by any process of its owner (a CI job
/// included). A replaced binary skips whatever checks its copy would have
/// made.
/// Verifying the running code and its copy (CDHash, Developer ID) only
/// protects when the code sudo started was genuine, which is the one thing
/// it cannot establish. The refusal instead names one command in which root
/// runs only Apple's system tools (sh, install, ditto, chown, chmod,
/// codesign — SIP-protected) to copy the CLI into a root-only directory and
/// verify that copy against Micropod's Developer ID requirement, and then
/// runs that copy, which repeats every check here. Nothing Micropod wrote
/// runs as root until Apple's codesign has verified it on a path only root
/// can change.
enum RuntimeAuthorityCommands {
    /// The shortest `--confirm` pin accepted: 12 hex characters (48 bits).
    static let minimumConfirmLength = 12

    static let usage = """
        usage: sudo /var/root/micropod-install/<version>/micropod runtime install-authority \
                 [--app <Micropod.app>] [--confirm <CDHash prefix>]
          Only for Micropod's dedicated Apple runtime; the Micropod engine never needs it.
          Run without sudo, it prints the one command that does it safely on this Mac.
          --confirm  optional pin: the setup CDHash or its first 12 or more hex characters; it refuses
                     when they differ. Without it, the install proceeds once every check passes.
        """

    static func run(
        _ args: [String],
        need: () -> DedicatedRuntimeNeed? = {
            DedicatedRuntimeUse.invokingUser().map { DedicatedRuntimeNeed.current(owner: $0) }
        }
    ) async throws {
        let parsed = try parseArgs(
            args, boolFlags: [], valueFlags: ["--app", "--confirm"], commandName: "install-authority")
        guard !parsed.has("--help") else {
            print(usage)
            return
        }
        let appArgument = parsed.value("--app").map(URL.init(fileURLWithPath:))
        guard geteuid() == 0 else {
            let need = need()
            print(guidance(app: appArgument, needed: need == .inUse ? true : nil, need: { _ in need ?? .inUse }))
            // Where nothing uses the dedicated runtime, saying so is the
            // answer, not a failure.
            guard need == .inUse || need == nil else { return }
            throw MicropodError.message("install-authority must run as root; nothing was changed")
        }
        let executable = try selfExecutable()
        if let problem = launchPathProblem(executable) {
            throw MicropodError.message(
                "Refusing to run as root from a path another account can change: \(problem). Nothing was changed.\n"
                    + guidance(app: appArgument, executable: executable))
        }
        do {
            try RuntimeCodeIdentity.verifyExecutable(executable, identifier: "com.skunkworq.micropod.cli")
        } catch {
            throw MicropodError.message(
                "Refusing to run as root: \(executable.path) is not Micropod's Developer ID-signed CLI")
        }

        let app = appArgument ?? URL(fileURLWithPath: "/Applications/Micropod.app")
        let resources = app.appendingPathComponent("Contents/Resources")
        let manifest = try RuntimeComponentManifest.verified(
            RuntimeNonblockingFile.read(
                resources.appendingPathComponent(RuntimeComponentManifest.fileName),
                limit: RuntimeComponentManifest.maximumBytes),
            signature: RuntimeNonblockingFile.read(
                resources.appendingPathComponent(RuntimeComponentManifest.signatureFileName), limit: 1024))
        guard manifest.authorityDefinitionSHA256 == RuntimeAuthority.definitionSHA256 else {
            throw MicropodError.message(
                "This CLI writes another LaunchDaemon definition than Micropod \(manifest.version) expects; run "
                    + "that release's own CLI")
        }

        // A sealed root-only copy is inspected, shown and installed: nothing
        // is read twice from the user-writable app.
        try RootRuntimeStorage.prepareRoot()
        let staging = IsolatedRuntimePolicy.root.appendingPathComponent(
            "components/install-" + UUID().uuidString + "/" + RuntimeComponentUpdater.bundleName)
        defer { try? RuntimeSecureCopy.remove(staging.deletingLastPathComponent()) }
        try RuntimeSecureCopy.copy(
            app.appendingPathComponent("Contents/Helpers/" + RuntimeComponentUpdater.bundleName), to: staging)
        let environment = NativeRuntimeComponentEnvironment(
            executable: IsolatedRuntimePolicy.authorityProgram, runningVersion: manifest.version)
        try environment.verifyCode(staging, notarized: true)
        let target = try environment.inspect(staging)
        guard target.cdhash == manifest.setup.cdhash, target.helperSHA256 == manifest.helper.sha256,
            target.apiSHA256 == manifest.api.sha256, target.guestSHA256 == manifest.guestSHA256,
            target.version == manifest.version, target.revision == manifest.sourceRevision
        else { throw MicropodError.message("The setup app does not match its signed manifest; nothing was changed") }
        let updater = RuntimeComponentUpdater(environment: environment)
        let marks = try updater.state()
        if let highest = marks.highestVersion.flatMap(ReleaseVersion.init), let version = manifest.releaseVersion,
            version < highest
        {
            throw MicropodError.message(
                "Micropod \(manifest.version) is older than \(highest), the newest this host ran")
        }
        if let floor = marks.securityFloor.flatMap(ReleaseVersion.init), let version = manifest.releaseVersion,
            version < floor
        {
            throw MicropodError.message("Micropod \(manifest.version) is below the signed security floor \(floor)")
        }
        let installer = RuntimeAuthorityInstaller(host: NativeRuntimeAuthorityInstallHost(cli: executable))
        let pending = installer.pending(target: target)

        print("Micropod runtime authority \(target.version) (\(target.revision.prefix(12)))")
        print("  setup CDHash        \(target.cdhash)")
        print("  helper SHA-256      \(target.helperSHA256)")
        print("  dedicated API       \(target.apiSHA256)")
        print("  guest tool          \(target.guestSHA256 ?? "none")")
        print("  definition SHA-256  \(RuntimeAuthority.definitionSHA256)")
        print("  program             \(IsolatedRuntimePolicy.authorityProgram.path)")
        print("  LaunchDaemon        \(IsolatedRuntimePolicy.authorityPlist.path)")
        print(
            "  steps               \(pending.isEmpty ? "none: already installed" : pending.map(\.rawValue).joined(separator: ", "))"
        )
        print(
            "The setup app is notarized and matches the release's signed manifest (CDHash, helper, API and guest "
                + "digests, version, revision).")
        guard !pending.isEmpty else { return }
        // Running this as root is the consent; the checks above are the
        // validation. --confirm, if given, pins the CDHash.
        if let confirmation = parsed.value("--confirm"), !confirmPins(confirmation, cdhash: target.cdhash) {
            throw MicropodError.message("--confirm does not match the CDHash shown; nothing was changed")
        }
        let done: [RuntimeAuthorityInstaller.Step]
        do {
            done = try installer.run(source: staging, manifest: manifest, target: target)
        } catch {
            // A staged authority counts for the high-water mark even when a
            // later step stopped; run install-authority again to finish.
            if installer.host.authorityIdentity() == target {
                try? updater.recordInstalled(version: target.version, floor: manifest.securityFloor)
            }
            throw error
        }
        try updater.recordInstalled(version: target.version, floor: manifest.securityFloor)
        // run() returns only once the legacy job is booted out, disabled and
        // its bundle immutable, and the authority's live helper is the target.
        print("Installed: \(done.map(\.rawValue).joined(separator: ", ")).")
        print("  legacy job          booted out, disabled; \(RuntimeSetupInstallation.installedURL.path) is schg")
        print("  authority           serving \(target.version)")
        print("Next, as yourself: `micropod runtime update` restarts the dedicated runtime onto it.")
        print("Optionally remove the old Login Items entry: Micropod Runtime Setup → Retire the Old Background Item.")
    }

    /// Where an administrator's sudo puts the CLI it runs install-authority
    /// from: root-only, one directory per release.
    static let installRoot = "/var/root/micropod-install"

    /// What to do, filled in for this Mac: whether it needs the runtime
    /// authority at all, then the one command that installs it safely from
    /// `executable` (this CLI) for `app`. `needed` overrides the check (the
    /// dedicated runtime's own first setup, which is asking for it).
    static func guidance(
        app: URL?, executable: URL? = try? selfExecutable(), version: String = MicropodBuildInfo.version,
        needed: Bool? = nil, environment: [String: String] = ProcessInfo.processInfo.environment,
        need: (uid_t) -> DedicatedRuntimeNeed = { DedicatedRuntimeNeed.current(owner: $0) }
    ) -> String {
        var lines: [String] = []
        let found: DedicatedRuntimeNeed? =
            needed == true ? .inUse : DedicatedRuntimeUse.invokingUser(environment: environment).map(need)
        switch found {
        case .absent: lines.append(DedicatedRuntimeUse.notNeeded)
        case .unused: lines.append(DedicatedRuntimeUse.optionalHere)
        case .inUse, nil: break
        }
        let needed = found == .inUse || found == nil
        let cli = executable ?? URL(fileURLWithPath: "/Applications/Micropod.app/Contents/MacOS/micropod-cli")
        let app = app ?? CLIInstall.kind(of: cli).appBundle ?? URL(fileURLWithPath: "/Applications/Micropod.app")
        lines.append(
            (needed ? "To install the runtime authority" : "Only if you want the dedicated Apple runtime")
                + ", run this one command. Root copies this CLI into \(installDirectory(version: version)), checks with Apple's "
                + "codesign that the copy is Micropod's Developer ID CLI, and runs only that copy:")
        lines.append("  " + safeCommand(version: version, cli: cli, app: app))
        return lines.joined(separator: "\n")
    }

    /// The directory root removes and recreates for `version`: its last
    /// component is never more than a plain version name, whatever the build
    /// was stamped with.
    static func installDirectory(version: String) -> String {
        let plain = CharacterSet.alphanumerics.union(CharacterSet(charactersIn: "._-+"))
        let name =
            !version.isEmpty && !version.hasPrefix(".") && version.unicodeScalars.allSatisfy(plain.contains)
            ? version : "current"
        return installRoot + "/" + name
    }

    /// One `sudo` command in which root runs only Apple's system tools until
    /// the copy it made is verified, then runs that copy: the procedure an
    /// administrator would type, with this Mac's paths and version in it.
    static func safeCommand(version: String, cli: URL, app: URL) -> String {
        let requirement =
            RuntimeCodeIdentity.developerID(IsolatedRuntimePolicy.teamIdentifier)
            + " and identifier \"com.skunkworq.micropod.cli\""
        let directory = installDirectory(version: version)
        let script = [
            "set -eu",
            "d=" + doubleQuoted(directory),
            "/usr/bin/install -d -o root -g wheel -m 0700 " + doubleQuoted(installRoot),
            "/bin/rm -rf \"$d\"",
            "/usr/bin/install -d -o root -g wheel -m 0700 \"$d\"",
            "/usr/bin/ditto --noextattr --noacl " + doubleQuoted(cli.path) + " \"$d/micropod\"",
            "/usr/sbin/chown root:wheel \"$d/micropod\"",
            "/bin/chmod 0755 \"$d/micropod\"",
            "/usr/bin/codesign --verify --strict -R=" + doubleQuoted(requirement) + " \"$d/micropod\"",
            "exec \"$d/micropod\" runtime install-authority --app " + doubleQuoted(app.path),
        ].joined(separator: "; ")
        return "sudo /bin/sh -c " + singleQuoted(script)
    }

    /// `text` inside double quotes for sh: `\\`, `"`, `$` and backquote escaped.
    static func doubleQuoted(_ text: String) -> String {
        var out = "\""
        for character in text {
            if "\\\"$`".contains(character) { out.append("\\") }
            out.append(character)
        }
        return out + "\""
    }

    /// `text` inside single quotes for the administrator's shell.
    static func singleQuoted(_ text: String) -> String {
        "'" + text.replacingOccurrences(of: "'", with: "'\\''") + "'"
    }

    /// Whether `confirmation` pins `cdhash`: at least
    /// ``minimumConfirmLength`` hex characters (or the whole CDHash), in any
    /// case, that begin it.
    static func confirmPins(_ confirmation: String, cdhash: String) -> Bool {
        let pin = confirmation.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        return pin.count >= minimumConfirmLength && pin.allSatisfy(\.isHexDigit)
            && cdhash.lowercased().hasPrefix(pin)
    }

    static func selfExecutable() throws -> URL {
        var count: UInt32 = 4096
        var path = [CChar](repeating: 0, count: Int(count))
        guard _NSGetExecutablePath(&path, &count) == 0 else {
            throw MicropodError.message("The CLI's own path is unavailable")
        }
        return try realPath(
            String(decoding: path.prefix(while: { $0 != 0 }).map { UInt8(bitPattern: $0) }, as: UTF8.self))
    }

    /// realpath(3): every link resolved, `/private` kept (Foundation's
    /// resolvingSymlinksInPath drops it, which would name a symbolic link).
    static func realPath(_ path: String) throws -> URL {
        guard let resolved = realpath(path, nil) else { throw MicropodError.message("\(path) cannot be resolved") }
        defer { free(resolved) }
        return URL(fileURLWithPath: String(cString: resolved))
    }

    /// Why running `executable` as root is unsafe, or nil: it and every
    /// ancestor must be owned by root (`owners` exists for tests), not
    /// writable by group or others, carry no ACL, and not be a symbolic link.
    static func launchPathProblem(_ executable: URL, owners: Set<uid_t> = [0]) -> String? {
        var path = executable.path  // already realpath(3); standardizing would drop /private
        while true {
            var info = stat()
            guard lstat(path, &info) == 0 else { return "\(path) is missing" }
            guard info.st_mode & S_IFMT != S_IFLNK else { return "\(path) is a symbolic link" }
            guard owners.contains(info.st_uid) else { return "\(path) is not owned by root" }
            guard info.st_mode & 0o022 == 0 else { return "\(path) is writable by group or others" }
            if let acl = acl_get_link_np(path, ACL_TYPE_EXTENDED) {
                defer { acl_free(UnsafeMutableRawPointer(acl)) }
                var entry: acl_entry_t?
                if acl_get_entry(acl, ACL_FIRST_ENTRY.rawValue, &entry) == 0 { return "\(path) carries an ACL" }
            }
            if path == "/" { return nil }
            path = (path as NSString).deletingLastPathComponent
            if path.isEmpty { path = "/" }
        }
    }
}
