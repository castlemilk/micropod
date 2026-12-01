import Foundation

// What the rig's jobs did with their caches, one record per job attempt, as
// the local Cuttlefish agent keeps them (`127.0.0.1:5555/cache/history`).
// The engine reports a cache's size and last use but not which job attached
// it how; the agent records each attempt's cache plan (the engine's own
// per-tool decision for the job), its golden-volume resolutions and its
// dependency-proxy counts. Only those curated facts are decoded: no paths
// beyond the cache mount, no environment, no package lists.

/// One job attempt's cache facts.
struct RigCacheAttempt: Equatable, Sendable, Identifiable {
    /// One tool in the engine's plan for the job (`guest.tools[]`).
    struct Tool: Equatable, Sendable {
        var kind: String
        /// env, path (attached) or skipped.
        var mode: String
        var reason: String?
        var layer: String?
        /// The store's scope (`global` for the shared L0 store).
        var scope: String?
        /// Empty: the store itself, read-write (a writer). `copy-on-write`:
        /// an overlay whose writes go with the job. `read-only`: bound
        /// read-only.
        var access: String?
        /// Go build only: the sealed generations under the job's view.
        var lowers: [String] = []
        /// Go build only: what the job wrote into its own layer, and what
        /// became of it at exit (`queued` for a seed, `not-pinned`…).
        var upperBytes: UInt64?
        var upperEntries: UInt64?
        var harvest: String?

        var attached: Bool { mode != "skipped" }
    }

    /// One Cuttlefish golden volume the job mounted (`report.stores[]`).
    struct Store: Equatable, Sendable {
        /// dep, build or path.
        var kind: String
        var ecosystem: String?
        var mountPath: String
        /// hit (an existing golden), seeded (from an earlier lineage) or
        /// cold (created empty).
        var golden: String
        /// What became of the job's writes (`queued`, `skipped-unchanged`,
        /// `refused-untrusted`…); nil when not reported.
        var commit: String?
        var volumeName: String?
    }

    /// The dependency proxy's answers to one client of the job.
    struct ProxyClient: Equatable, Sendable {
        var client: String
        var requests: UInt64
        var localHits: UInt64
        var upstream: UInt64
        var errors: UInt64
    }

    struct Proxy: Equatable, Sendable {
        var requests: UInt64
        var localHits: UInt64
        var upstreamBytes: UInt64
        var servedBytes: UInt64
        var clients: [ProxyClient]
    }

    var sequence: UInt64
    var at: Date
    var project: String?
    var node: String?
    /// trusted or untrusted: the engine plan's tier, else the report's.
    var trust: String?
    var trustFrom: String?
    /// The engine scope the plan used.
    var scope: String?
    /// The engine could not read the job's plan.
    var planUnreadable = false
    var tools: [Tool] = []
    var stores: [Store] = []
    var proxy: Proxy?
    var executionMs: UInt64?

    var id: UInt64 { sequence }
}

/// One page of `/cache/history`: the envelope fields the window needs and
/// the attempts in it. Malformed records are dropped, not fatal: one odd
/// record must not hide the rest of the page.
struct RigCacheHistoryPage: Equatable, Sendable {
    var historyId: String
    var status: String
    var lastSequence: UInt64
    var oldestSequence: UInt64
    var nextAfter: UInt64
    var truncatedBefore: Bool
    var attempts: [RigCacheAttempt]
    /// Records on the page, attempts or not (a session start is one).
    var records: Int

    static let byteLimit = 262_144
    static let version = "cache-history-v1"
    static let maxString = 512

    static func decode(_ data: Data) throws -> RigCacheHistoryPage {
        guard data.count <= byteLimit,
            let object = try JSONSerialization.jsonObject(with: data) as? [String: Any],
            object["schemaVersion"] as? String == version
        else { throw RigCacheHistoryError.unreadable }
        let status = string(object["status"]) ?? ""
        let historyId = string(object["historyId"]) ?? ""
        guard status != "available" || !historyId.isEmpty else { throw RigCacheHistoryError.unreadable }
        let events = (object["events"] as? [Any]) ?? []
        guard events.count <= 256 else { throw RigCacheHistoryError.unreadable }
        return RigCacheHistoryPage(
            historyId: historyId, status: status, lastSequence: uint(object["lastSequence"]) ?? 0,
            oldestSequence: uint(object["oldestSequence"]) ?? 0, nextAfter: uint(object["nextAfter"]) ?? 0,
            truncatedBefore: object["truncatedBefore"] as? Bool ?? false,
            attempts: events.compactMap { ($0 as? [String: Any]).flatMap(attempt) }, records: events.count)
    }

    static func attempt(_ event: [String: Any]) -> RigCacheAttempt? {
        guard event["kind"] as? String == "attempt", let sequence = uint(event["sequence"]),
            let attempt = event["attempt"] as? [String: Any], let report = attempt["report"] as? [String: Any],
            let at = date(string(event["recordedAt"]) ?? string(attempt["observedAt"]))
        else { return nil }
        var out = RigCacheAttempt(
            sequence: sequence, at: at, project: string(attempt["projectId"]), node: string(attempt["nodeId"]))
        out.trust = tier(string(report["trust"]))
        if let guest = report["guest"] as? [String: Any] {
            out.planUnreadable = string(guest["plan"]) == "unreadable"
            out.trust = tier(string(guest["trust"])) ?? out.trust
            out.trustFrom = string(guest["trustFrom"])
            out.scope = string(guest["scope"])
            out.tools = ((guest["tools"] as? [Any]) ?? []).prefix(64).compactMap {
                ($0 as? [String: Any]).flatMap(tool)
            }
        }
        out.stores = ((report["stores"] as? [Any]) ?? []).prefix(64).compactMap {
            ($0 as? [String: Any]).flatMap(store)
        }
        if let proxy = report["proxy"] as? [String: Any] {
            out.proxy = RigCacheAttempt.Proxy(
                requests: uint(proxy["requests"]) ?? 0, localHits: uint(proxy["localHits"]) ?? 0,
                upstreamBytes: uint(proxy["upstreamBytes"]) ?? 0, servedBytes: uint(proxy["servedBytes"]) ?? 0,
                clients: ((proxy["clients"] as? [Any]) ?? []).prefix(16).compactMap { item in
                    guard let client = item as? [String: Any], let name = string(client["client"]) else { return nil }
                    return RigCacheAttempt.ProxyClient(
                        client: name, requests: uint(client["requests"]) ?? 0,
                        localHits: uint(client["localHits"]) ?? 0, upstream: uint(client["upstream"]) ?? 0,
                        errors: uint(client["errors"]) ?? 0)
                })
        }
        if let phases = report["phases"] as? [String: Any] { out.executionMs = uint(phases["executionMs"]) }
        return out
    }

    private static func tool(_ object: [String: Any]) -> RigCacheAttempt.Tool? {
        guard let kind = string(object["kind"]), let mode = string(object["mode"]) else { return nil }
        return RigCacheAttempt.Tool(
            kind: kind, mode: mode, reason: string(object["reason"]), layer: string(object["layer"]),
            scope: string(object["scope"]), access: string(object["access"]),
            lowers: ((object["lowers"] as? [Any]) ?? []).prefix(8).compactMap { string($0) },
            upperBytes: uint(object["upperBytes"]), upperEntries: uint(object["upperEntries"]),
            harvest: string(object["harvest"]))
    }

    private static func store(_ object: [String: Any]) -> RigCacheAttempt.Store? {
        guard let kind = string(object["kind"]), let mountPath = string(object["mountPath"]),
            let golden = string(object["golden"])
        else { return nil }
        return RigCacheAttempt.Store(
            kind: kind, ecosystem: string(object["ecosystem"]), mountPath: mountPath, golden: golden,
            commit: string(object["commit"]), volumeName: string(object["volumeName"]))
    }

    private static func tier(_ value: String?) -> String? {
        ["trusted", "untrusted", "readonly"].contains(value ?? "") ? value : nil
    }

    static func string(_ value: Any?) -> String? {
        guard let text = value as? String, !text.isEmpty, text.count <= maxString else { return nil }
        return text
    }

    static func uint(_ value: Any?) -> UInt64? {
        guard let number = value as? NSNumber, number.doubleValue >= 0, number.doubleValue.isFinite else { return nil }
        return number.uint64Value
    }

    static func date(_ text: String?) -> Date? { CICacheTelemetry.date(text) }
}

enum RigCacheHistoryError: Error, LocalizedError {
    case unreadable
    case unavailable(String)

    var errorDescription: String? {
        switch self {
        case .unreadable: "the Cuttlefish agent's cache history is not in a form this build reads"
        case .unavailable(let status): "the Cuttlefish agent reports its cache history \(status)"
        }
    }
}

/// The attempts of the last `span`, kept in memory only (a rig monitor
/// writes nothing outside its preferences), and the cursor to read on from.
struct RigCacheHistoryWindow: Equatable, Sendable {
    /// How far back the matrix and the timeline look.
    static let span: TimeInterval = 24 * 3600
    /// Records read back on a first read or after the agent's history
    /// changed: the newest ones, about forty to a page.
    static let backfillRecords: UInt64 = 640
    static let firstReadPages = 18
    static let laterReadPages = 4
    static let attemptLimit = 4000

    var historyId: String?
    /// The last sequence read.
    var cursor: UInt64 = 0
    var attempts: [RigCacheAttempt] = []
    var lastSequence: UInt64 = 0
    /// The sequence this window began after: above zero, records before it
    /// were not read (a backfill), so the window is complete only from the
    /// first one read.
    var startSequence: UInt64 = 0
    var firstReadAt: Date?
    /// The agent dropped records between two reads.
    var gap = false

    /// Where a read should start instead of the cursor: the newest
    /// `backfillRecords` of a history this window has not read, or of one
    /// that went back past the cursor. Nil: read on from the cursor.
    func jump(for page: RigCacheHistoryPage) -> UInt64? {
        guard historyId != page.historyId || cursor > page.lastSequence else { return nil }
        let floor = page.oldestSequence > 0 ? page.oldestSequence - 1 : 0
        let back = page.lastSequence > Self.backfillRecords ? page.lastSequence - Self.backfillRecords : 0
        return max(floor, back)
    }

    mutating func reset(historyId: String, from sequence: UInt64) {
        self = RigCacheHistoryWindow()
        self.historyId = historyId
        cursor = sequence
        startSequence = sequence
    }

    /// Takes one page read after the cursor; returns whether more follow.
    mutating func apply(_ page: RigCacheHistoryPage, now: Date) -> Bool {
        if page.oldestSequence > cursor + 1, !attempts.isEmpty { gap = true }
        let fresh = page.attempts.filter { $0.sequence > cursor }
        if firstReadAt == nil, startSequence > 0, let first = fresh.map(\.at).min() { firstReadAt = first }
        attempts += fresh
        cursor = max(cursor, page.nextAfter, fresh.map(\.sequence).max() ?? 0)
        lastSequence = page.lastSequence
        prune(now: now)
        return page.records > 0 && cursor < page.lastSequence
    }

    /// Drops what fell out of the span.
    mutating func prune(now: Date) {
        let floor = now.addingTimeInterval(-Self.span)
        attempts.removeAll { $0.at < floor }
        if attempts.count > Self.attemptLimit { attempts.removeFirst(attempts.count - Self.attemptLimit) }
    }

    /// The earliest time the window has every record from, when that is
    /// later than `span` ago (a backfill that began inside the span).
    func coveredFrom(now: Date) -> Date? {
        guard let firstReadAt, firstReadAt > now.addingTimeInterval(-Self.span) else { return nil }
        return firstReadAt
    }
}

/// Reads `/cache/history` through the loopback-only telemetry reader.
enum RigCacheHistoryReader {
    static func page(after: UInt64) async throws -> RigCacheHistoryPage {
        var url = URLComponents(url: LocalCICacheHistoryPageReader.endpoint, resolvingAgainstBaseURL: false)!
        url.queryItems = [URLQueryItem(name: "after", value: String(after)), URLQueryItem(name: "limit", value: "128")]
        let data = try await LocalCICacheTelemetryReader.readData(
            from: url.url!, byteLimit: RigCacheHistoryPage.byteLimit)
        let page = try RigCacheHistoryPage.decode(data)
        guard page.status == "available" else { throw RigCacheHistoryError.unavailable(page.status) }
        return page
    }
}
