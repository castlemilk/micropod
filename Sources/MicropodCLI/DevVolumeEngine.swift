import Darwin
import Foundation

/// The Micropod runtime data and the engine shares a development volume can
/// carry. Both run the CLI's own commands, so the volume tool reuses their
/// checks:
/// - `storage set` refuses while the hvf machine runs, and keeps its sparse
///   disk images sparse.
/// - `machine volume share add` validates the share and records it in
///   machine.json.
enum DevVolumeEngine {
    /// Where the runtime data goes on the volume.
    static func root(_ volume: DevVolume) -> String { volume.payload + "/runtime" }

    /// The root `micropod storage set` recorded in `~/.micropod/storage.json`,
    /// or nil when the data is on the internal disk.
    static func configuredRoot(home: String = NSHomeDirectory()) -> String? {
        guard let data = FileManager.default.contents(atPath: home + "/.micropod/storage.json"),
            let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any]
        else { return nil }
        return object["root"] as? String
    }

    static func relocated(_ volume: DevVolume, home: String = NSHomeDirectory()) -> Bool {
        configuredRoot(home: home) == root(volume)
    }

    /// True while the hvf machine's supervisor holds `hvf/run/supervisor.lock`.
    /// This mirrors `StorageLocation.hvfMachineRunning`, which `storage set`
    /// checks again before it touches anything.
    static func machineRunning(home: String = NSHomeDirectory()) -> Bool {
        let fd = open(home + "/.micropod/hvf/run/supervisor.lock", O_RDONLY | O_CLOEXEC)
        guard fd >= 0 else { return false }
        defer { close(fd) }
        while true {
            if flock(fd, LOCK_SH | LOCK_NB) == 0 {
                flock(fd, LOCK_UN)
                return false
            }
            if errno == EINTR { continue }
            return errno == EWOULDBLOCK
        }
    }

    /// The `micropod` arguments that bring the runtime data to the requested
    /// side. Returns nil when the data is already there, or was never requested.
    static func step(_ volume: DevVolume, migrating: Bool, home: String = NSHomeDirectory()) -> [String]? {
        guard volume.engine == true else { return nil }
        let there = relocated(volume, home: home)
        if migrating { return there ? nil : ["storage", "set", root(volume), "--migrate"] }
        return there ? ["storage", "reset", "--migrate"] : nil
    }

    /// The engine share for a tree: `dev-<tree>`, made of `[a-z0-9_-]` and at
    /// most 28 characters, so the Virtio-FS tag `mp-vol-<name>` fits in the
    /// device's 36-byte tag field.
    static func shareName(_ tree: String) -> String {
        let cleaned = ("dev-" + tree).lowercased().map { character -> Character in
            character.isASCII && (character.isLetter || character.isNumber || character == "_" || character == "-")
                ? character : "-"
        }
        return String(String(cleaned).prefix(28))
    }

    /// `micropod` arguments that register `tree`'s copy on the volume as an
    /// engine share. Containers that use the host socket may bind it
    /// read-write, as they may bind the home workspace.
    static func shareArguments(_ tree: DevVolume.Tree, volume: DevVolume) -> [String] {
        [
            "--json", "machine", "volume", "share", "add", shareName(tree.name), volume.destination(tree),
            "--default-access", "rw",
        ]
    }

    /// What `status` says when the runtime data is on the volume and the
    /// volume is locked or not mounted.
    static func unavailableNote(locked: Bool) -> String {
        "Micropod's runtime data is on this volume, which is \(locked ? "locked" : "not mounted"): "
            + "the hvf machine cannot start until `micropod storage dev-volume mount` "
            + "\(locked ? "unlocks" : "mounts") it."
    }

    static func executable() throws -> String {
        guard let path = Bundle.main.executableURL?.resolvingSymlinksInPath().path else {
            throw DevVolumeError("Cannot locate the micropod executable")
        }
        return path
    }
}
