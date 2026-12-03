import Foundation

/// One line of `micropod setup --events`: newline-delimited JSON a caller
/// (the app's "Set up Micropod engine") reads while setup runs, instead of
/// scraping the lines a person reads. Every step and extra step is
/// `started`/`detail`/`finished`; the last line is the `result`.
public struct HVFSetupEvent: Codable, Sendable, Equatable {
    public enum Kind: String, Codable, Sendable {
        /// A step that takes a while (a copy, a download, a boot) has begun.
        case started
        /// A line of a running step's progress.
        case detail
        /// A step ended: `state` is done, kept, skipped, failed or pending.
        case finished
        /// Setup ended: `ok`, and when not, `failure` and `retry`.
        case result
    }

    public var kind: Kind
    /// runtime-files, disk, cache-disk, start, default-runtime, or an extra
    /// step: autostart, api, links, sandbox-kernel, docker, and, last,
    /// `--make-default`'s default.
    public var step: String?
    public var state: String?
    public var detail: String
    /// 1-based position of a finished step, of `total`.
    public var index: Int?
    public var total: Int?
    public var ok: Bool?
    /// Where setup stopped and why ("disk: …").
    public var failure: String?
    /// The one command that finishes setup from a terminal, when it is not
    /// simply the same command again.
    public var retry: String?
    /// The result's: runtimes.json's default is the engine. Setup changes
    /// it only with `--make-default`; `micropod runtime use hvf` does.
    public var engineIsDefault: Bool?

    public init(
        kind: Kind, step: String? = nil, state: String? = nil, detail: String = "", index: Int? = nil,
        total: Int? = nil, ok: Bool? = nil, failure: String? = nil, retry: String? = nil,
        engineIsDefault: Bool? = nil
    ) {
        self.kind = kind
        self.step = step
        self.state = state
        self.detail = detail
        self.index = index
        self.total = total
        self.ok = ok
        self.failure = failure
        self.retry = retry
        self.engineIsDefault = engineIsDefault
    }

    /// The event as one line of JSON (no newline).
    public func line() -> String {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        return String(decoding: (try? encoder.encode(self)) ?? Data("{}".utf8), as: UTF8.self)
    }

    /// A line `line()` wrote; nil for anything else (a stray log line).
    public static func parse(_ line: Substring) -> HVFSetupEvent? {
        let trimmed = line.trimmingCharacters(in: .whitespaces)
        guard trimmed.hasPrefix("{") else { return nil }
        return try? JSONDecoder().decode(HVFSetupEvent.self, from: Data(trimmed.utf8))
    }
}

/// The disk image download's progress line, written by the installer while
/// it pulls and read back by the app for a determinate progress bar.
public enum HVFDownloadProgress {
    static let prefix = "downloading "

    /// "downloading docker:29.9.3-dind: 45 MiB of 128 MiB (35%)".
    public static func line(reference: String, done: Int64, total: Int64) -> String {
        let percent = total > 0 ? " (\(min(100, Int(done * 100 / total)))%)" : ""
        return "\(prefix)\(shortName(reference)): \(mib(done)) of \(mib(total))\(percent)"
    }

    /// The bytes downloaded and expected, from a `line(...)`.
    public static func parse(_ line: String) -> (done: Int64, total: Int64)? {
        guard line.hasPrefix(prefix), let colon = line.range(of: ": ", options: .backwards) else { return nil }
        let numbers = line[colon.upperBound...].split(separator: " ")
        // ["45", "MiB", "of", "128", "MiB", "(35%)"]
        guard numbers.count >= 5, numbers[1] == "MiB", numbers[2] == "of", numbers[4] == "MiB",
            let done = Int64(numbers[0]), let total = Int64(numbers[3])
        else { return nil }
        return (done << 20, total << 20)
    }

    /// `docker.io/library/docker:29.9.3-dind@sha256:…` → `docker:29.9.3-dind`.
    public static func shortName(_ reference: String) -> String {
        let name = reference.split(separator: "@").first.map(String.init) ?? reference
        return name.replacingOccurrences(of: "docker.io/library/", with: "")
    }

    static func mib(_ bytes: Int64) -> String { "\(max(0, bytes) >> 20) MiB" }

    /// Adds up a pull's size events and reports at most once a second or
    /// every 5 %, whichever comes first, so a slow link still shows motion
    /// and a fast one does not flood the caller.
    public final class Meter: @unchecked Sendable {
        private let lock = NSLock()
        private var done: Int64 = 0
        private var total: Int64 = 0
        private var lastReport: ContinuousClock.Instant?
        private var lastPercent = -1
        private let reference: String
        private let report: @Sendable (String) -> Void
        private let now: @Sendable () -> ContinuousClock.Instant

        public init(
            reference: String, now: @escaping @Sendable () -> ContinuousClock.Instant = { .now },
            report: @escaping @Sendable (String) -> Void
        ) {
            self.reference = reference
            self.now = now
            self.report = report
        }

        public func add(done delta: Int64 = 0, total totalDelta: Int64 = 0) {
            let line: String? = lock.withLock {
                done += delta
                total += totalDelta
                guard total > 0 else { return nil }
                let percent = Int(min(done, total) * 100 / total)
                let instant = now()
                let due = lastReport.map { instant - $0 >= .seconds(1) } ?? true
                guard percent != lastPercent, due || percent >= lastPercent + 5 || percent == 100 else { return nil }
                lastPercent = percent
                lastReport = instant
                return HVFDownloadProgress.line(reference: reference, done: min(done, total), total: total)
            }
            if let line { report(line) }
        }
    }
}
