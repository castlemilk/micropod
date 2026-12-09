import Foundation

/// Why the app's control socket is not open, kept in a file beside it while
/// the app keeps trying: `micropod status` and `micropod doctor` read it, as
/// they cannot ask the app over the socket that failed. The app writes it on
/// each failed attempt and removes it once the socket is up.
public struct AppControlFailure: Codable, Sendable, Equatable {
    /// The first failure of this run of failures.
    public var since: Date
    /// The latest.
    public var at: Date
    public var attempts: Int
    public var failure: String
    /// How long until the app tries again.
    public var retryInSeconds: Double

    public init(since: Date, at: Date, attempts: Int, failure: String, retryInSeconds: Double) {
        self.since = since
        self.at = at
        self.attempts = attempts
        self.failure = failure
        self.retryInSeconds = retryInSeconds
    }

    /// `<socket>.failure.json`.
    public static func url(socketPath: String) -> URL { URL(fileURLWithPath: socketPath + ".failure.json") }

    public static func read(socketPath: String = AppControlClient.defaultSocketPath) -> AppControlFailure? {
        guard let data = try? Data(contentsOf: url(socketPath: socketPath), options: .mappedIfSafe),
            data.count <= 64 * 1024
        else { return nil }
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        return try? decoder.decode(AppControlFailure.self, from: data)
    }

    public func write(socketPath: String) throws {
        let encoder = JSONEncoder()
        encoder.dateEncodingStrategy = .iso8601
        encoder.outputFormatting = [.sortedKeys]
        try encoder.encode(self).write(to: Self.url(socketPath: socketPath), options: .atomic)
    }

    public static func remove(socketPath: String) {
        try? FileManager.default.removeItem(at: url(socketPath: socketPath))
    }

    /// One line for `micropod status` and `micropod doctor`.
    public var summary: String {
        let formatter = ISO8601DateFormatter()
        return "control socket failing since \(formatter.string(from: since)) (\(attempts) attempt(s), next in "
            + "\(Int(retryInSeconds.rounded())) s): \(failure)"
    }
}
