import Foundation

/// The engine's account of anonymous volumes no container references
/// (`GET /micropod/volumes/anonymous`): as on dockerd, a container removed
/// without its volumes leaves them; the engine removes each once nothing has
/// referenced it for its grace period, since nothing else would on a rig.
public struct HVFAnonymousVolumes: Sendable, Equatable, Codable {
    /// Anonymous volumes no container references now.
    public var dangling: Int
    /// How long ago the oldest of them was first found unreferenced.
    public var oldestDanglingSeconds: Int
    /// How long one stays unreferenced before the engine removes it.
    public var removeAfterSeconds: Int
    /// Removals since the engine started, and those that failed.
    public var removed: Int
    public var failed: Int

    enum CodingKeys: String, CodingKey {
        case dangling
        case oldestDanglingSeconds = "oldest_dangling_seconds"
        case removeAfterSeconds = "remove_after_seconds"
        case removed, failed
    }

    public init(dangling: Int, oldestDanglingSeconds: Int, removeAfterSeconds: Int, removed: Int, failed: Int) {
        self.dangling = dangling
        self.oldestDanglingSeconds = oldestDanglingSeconds
        self.removeAfterSeconds = removeAfterSeconds
        self.removed = removed
        self.failed = failed
    }

    /// The `volumes:` line of `micropod machine status`.
    public var summary: String {
        let grace = Self.duration(removeAfterSeconds)
        var parts = ["\(dangling) anonymous unreferenced (removed after \(grace) unreferenced)"]
        if dangling > 0 { parts.append("oldest \(Self.duration(oldestDanglingSeconds))") }
        parts.append("\(removed) removed since the engine started")
        if failed > 0 { parts.append("\(failed) removals failed (the engine log says why)") }
        return parts.joined(separator: "; ")
    }

    /// Whole hours as hours, whole minutes as minutes, else seconds.
    static func duration(_ seconds: Int) -> String {
        if seconds >= 3600 && seconds % 3600 == 0 { return "\(seconds / 3600)h" }
        if seconds >= 7200 { return "\(seconds / 3600)h" }
        if seconds >= 120 { return "\(seconds / 60)m" }
        return "\(seconds)s"
    }
}

extension HVFMachineClient {
    /// Asks the running engine about its unreferenced anonymous volumes. Nil
    /// while the machine is not running, or from an engine that predates the
    /// report; never boots the machine and never throws.
    public func anonymousVolumes(timeout: Duration = .seconds(3)) async -> HVFAnonymousVolumes? {
        guard isServing,
            let response = try? await docker.request("GET", "/micropod/volumes/anonymous", timeout: timeout),
            response.status == 200
        else { return nil }
        return try? JSONDecoder().decode(HVFAnonymousVolumes.self, from: response.body)
    }
}
