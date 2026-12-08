import Foundation
import MicropodCore

extension HVFMachineCachePolicy {
    /// `eviction`: the janitor's caps, watermarks, live trim, schedule and
    /// protected scopes, beyond the top-level `maxBytes` (the ceiling),
    /// `minFreeBytes` (the floor) and `maxAgeDays` (guest/runner
    /// `caches_eviction_policy_linux.go`). Every field is optional: nil is
    /// the default, and the defaults alone keep a cache disk with no
    /// configuration from filling with one unit that containers hold the
    /// whole time.
    ///
    /// ```json
    /// "eviction": {"unitCapPct": 50, "liveTrimIdleSeconds": 21600,
    ///              "protectedScopes": ["release-*"], "scopes": {"main": {"priority": 10}}}
    /// ```
    ///
    /// The guest reads its policy file again within seconds, so a change
    /// applies to the running machine without a restart and without
    /// touching a running container.
    public struct Eviction: Codable, Sendable, Equatable {
        /// One scope's own settings.
        public struct ScopeOverride: Codable, Sendable, Equatable {
            /// A standing cap on everything the scope holds.
            public var capBytes: UInt64?
            /// Lower goes first when a pass must free space (-100...100, 0 by default).
            public var priority: Int?

            public init(capBytes: UInt64? = nil, priority: Int? = nil) {
                self.capBytes = capBytes
                self.priority = priority
            }

            public var isEmpty: Bool { capBytes == nil && priority == nil }
        }

        /// One tool kind's own settings.
        public struct ToolOverride: Codable, Sendable, Equatable {
            /// The cap of each unit of the kind, instead of the unit cap.
            public var capBytes: UInt64?
            /// false keeps the kind's in-use units whole.
            public var liveTrim: Bool?

            public init(capBytes: UInt64? = nil, liveTrim: Bool? = nil) {
                self.capBytes = capBytes
                self.liveTrim = liveTrim
            }

            public var isEmpty: Bool { capBytes == nil && liveTrim == nil }
        }

        /// No single unit above this share of the budget (`maxBytes`, else
        /// the cache disk less its floor); 0 is no share cap.
        public var unitCapPct: Int?
        /// No single unit above this many bytes (wins over `unitCapPct`).
        public var unitCapBytes: UInt64?
        /// A pass that finds the stores over `maxBytes` trims them to this
        /// share of it.
        public var lowWaterPct: Int?
        /// The free space a pass started by the floor frees up to.
        public var targetFreeBytes: UInt64?
        /// In-use units whose tool tolerates it give up entries nobody used
        /// within `liveTrimIdleSeconds`. Experimental and off unless set; only
        /// for units held by writers bound to the store, never through
        /// copy-on-write views (every holder on a rig with the sealed Go store).
        public var liveTrim: Bool?
        public var liveTrimIdleSeconds: Int?
        /// How long a unit that cannot be trimmed entry by entry must have
        /// gone unused before its cap evicts it whole on a pass with no
        /// space to free.
        public var capIdleSeconds: Int?
        /// How often the janitor runs a pass on its own, and how long one
        /// pass may run.
        public var intervalSeconds: Int?
        public var passBudgetSeconds: Int?
        /// Scopes (or `name*` prefixes) no pass evicts or trims.
        public var protectedScopes: [String]?
        public var scopes: [String: ScopeOverride]?
        public var tools: [String: ToolOverride]?
        /// Unknown keys, passed through.
        public var extra: [String: JSONValue]

        public init(
            unitCapPct: Int? = nil, unitCapBytes: UInt64? = nil, lowWaterPct: Int? = nil,
            targetFreeBytes: UInt64? = nil, liveTrim: Bool? = nil, liveTrimIdleSeconds: Int? = nil,
            capIdleSeconds: Int? = nil, intervalSeconds: Int? = nil, passBudgetSeconds: Int? = nil,
            protectedScopes: [String]? = nil,
            scopes: [String: ScopeOverride]? = nil, tools: [String: ToolOverride]? = nil,
            extra: [String: JSONValue] = [:]
        ) {
            self.unitCapPct = unitCapPct
            self.unitCapBytes = unitCapBytes
            self.lowWaterPct = lowWaterPct
            self.targetFreeBytes = targetFreeBytes
            self.liveTrim = liveTrim
            self.liveTrimIdleSeconds = liveTrimIdleSeconds
            self.capIdleSeconds = capIdleSeconds
            self.intervalSeconds = intervalSeconds
            self.passBudgetSeconds = passBudgetSeconds
            self.protectedScopes = protectedScopes
            self.scopes = scopes
            self.tools = tools
            self.extra = extra
        }

        // The defaults and bounds; the guest holds the same numbers.
        public static let defaultUnitCapPct = 50
        public static let defaultLowWaterPct = 90
        /// Go's cache contract (cmd/go/internal/cache/cache.go): an output
        /// Get returned exists until the go command ends, and Go's own trim
        /// leaves what was used in the last day. Go refreshes an entry's
        /// mtime at most once an hour, so an entry hit at T0 has an mtime of
        /// T0-1h or later and is opened later through the action's built
        /// file: a go command is safe only if it ends within the idle age
        /// less that hour. A day by default, as Go's own rule; never under 6 h.
        public static let defaultLiveTrimIdleSeconds = 24 * 3600
        public static let liveTrimIdleRange = 21600...604_800
        public static let defaultCapIdleSeconds = 6 * 3600
        public static let capIdleRange = 3600...2_592_000
        public static let defaultIntervalSeconds = 300
        public static let intervalRange = 30...86400
        public static let defaultPassBudgetSeconds = 120
        public static let passBudgetRange = 5...3600
        public static let unitCapPctRange = 5...100
        public static let lowWaterRange = 50...99
        public static let priorityRange = -100...100
        public static let minCapBytes: UInt64 = 64 << 20
        /// The kinds whose in-use stores may lose cold entries: only Go's
        /// build cache, which reads a missing entry as a miss and trims
        /// itself under running go commands. Every other store is read in
        /// place by the install or build that uses it.
        public static let liveTrimKinds: Set<String> = ["gobuild"]

        static let knownKeys: Set<String> = [
            "unitCapPct", "unitCapBytes", "lowWaterPct", "targetFreeBytes", "liveTrim", "liveTrimIdleSeconds",
            "capIdleSeconds", "intervalSeconds", "passBudgetSeconds", "protectedScopes", "scopes", "tools",
        ]

        public init(from decoder: any Decoder) throws {
            let c = try decoder.container(keyedBy: HVFJSONKey.self)
            func key(_ name: String) -> HVFJSONKey { HVFJSONKey(name) }
            unitCapPct = try c.decodeIfPresent(Int.self, forKey: key("unitCapPct"))
            unitCapBytes = try c.decodeIfPresent(UInt64.self, forKey: key("unitCapBytes"))
            lowWaterPct = try c.decodeIfPresent(Int.self, forKey: key("lowWaterPct"))
            targetFreeBytes = try c.decodeIfPresent(UInt64.self, forKey: key("targetFreeBytes"))
            liveTrim = try c.decodeIfPresent(Bool.self, forKey: key("liveTrim"))
            liveTrimIdleSeconds = try c.decodeIfPresent(Int.self, forKey: key("liveTrimIdleSeconds"))
            capIdleSeconds = try c.decodeIfPresent(Int.self, forKey: key("capIdleSeconds"))
            intervalSeconds = try c.decodeIfPresent(Int.self, forKey: key("intervalSeconds"))
            passBudgetSeconds = try c.decodeIfPresent(Int.self, forKey: key("passBudgetSeconds"))
            protectedScopes = try c.decodeIfPresent([String].self, forKey: key("protectedScopes"))
            scopes = try c.decodeIfPresent([String: ScopeOverride].self, forKey: key("scopes"))
            tools = try c.decodeIfPresent([String: ToolOverride].self, forKey: key("tools"))
            extra = try HVFJSONKey.unknown(in: c, known: Self.knownKeys)
        }

        public func encode(to encoder: any Encoder) throws {
            var c = encoder.container(keyedBy: HVFJSONKey.self)
            func key(_ name: String) -> HVFJSONKey { HVFJSONKey(name) }
            try c.encodeIfPresent(unitCapPct, forKey: key("unitCapPct"))
            try c.encodeIfPresent(unitCapBytes, forKey: key("unitCapBytes"))
            try c.encodeIfPresent(lowWaterPct, forKey: key("lowWaterPct"))
            try c.encodeIfPresent(targetFreeBytes, forKey: key("targetFreeBytes"))
            try c.encodeIfPresent(liveTrim, forKey: key("liveTrim"))
            try c.encodeIfPresent(liveTrimIdleSeconds, forKey: key("liveTrimIdleSeconds"))
            try c.encodeIfPresent(capIdleSeconds, forKey: key("capIdleSeconds"))
            try c.encodeIfPresent(intervalSeconds, forKey: key("intervalSeconds"))
            try c.encodeIfPresent(passBudgetSeconds, forKey: key("passBudgetSeconds"))
            if let protectedScopes, !protectedScopes.isEmpty {
                try c.encode(protectedScopes, forKey: key("protectedScopes"))
            }
            if let scopes, !scopes.isEmpty { try c.encode(scopes, forKey: key("scopes")) }
            if let tools, !tools.isEmpty { try c.encode(tools, forKey: key("tools")) }
            for (name, value) in extra where !Self.knownKeys.contains(name) {
                try c.encode(value, forKey: key(name))
            }
        }

        /// Nothing set: every default (machine.json then leaves `eviction` out).
        public var isEmpty: Bool { self == Eviction() }

        /// The free-space floor the guest keeps: minFreeBytes, at least 5 %
        /// of the cache disk (when its size is known) and 2 GiB.
        public static func floor(minFreeBytes: UInt64?, cacheDiskBytes: UInt64?) -> UInt64 {
            max(minFreeBytes ?? 0, 2 << 30, (cacheDiskBytes ?? 0) / 100 * 5)
        }

        /// Refuses what the guest would drop, and contradictions, each with
        /// what is wrong and the one command that fixes it.
        public func validate(maxBytes: UInt64?, minFreeBytes: UInt64?, cacheDiskBytes: UInt64? = nil) throws {
            func invalid(_ detail: String, fix: String) -> MicropodError {
                .message("invalidArgument: hvf cache policy: eviction.\(detail); `micropod cache policy \(fix)`")
            }
            let size = HVFMachineCacheEvictionText.size
            if let pct = unitCapPct, pct != 0, !Self.unitCapPctRange.contains(pct) {
                throw invalid("unitCapPct \(pct) is outside 5...100 (0 for no share cap)", fix: "--unit-cap 50%")
            }
            if let bytes = unitCapBytes {
                guard bytes >= Self.minCapBytes else {
                    throw invalid("unitCapBytes \(size(bytes)) is below 64 MiB", fix: "--unit-cap 20g")
                }
                if let maxBytes, bytes > maxBytes {
                    throw invalid(
                        "unitCapBytes \(size(bytes)) is above maxBytes \(size(maxBytes)): the ceiling stops every unit "
                            + "first", fix: "--unit-cap 50%")
                }
            }
            if let pct = lowWaterPct, !Self.lowWaterRange.contains(pct) {
                throw invalid(
                    "lowWaterPct \(pct) is outside 50...99: a pass over the ceiling trims the stores to that share "
                        + "of it, below the ceiling itself", fix: "--low-water 90%")
            }
            if let target = targetFreeBytes {
                let floor = Self.floor(minFreeBytes: minFreeBytes, cacheDiskBytes: cacheDiskBytes)
                guard target > floor else {
                    throw invalid(
                        "targetFreeBytes \(size(target)) is not above the free-space floor \(size(floor)) (minFreeBytes, "
                            + "at least 5% of the cache disk and 2 GiB): a pass started below the floor would stop "
                            + "before it freed anything", fix: "--target-free auto")
                }
            }
            if let seconds = liveTrimIdleSeconds, !Self.liveTrimIdleRange.contains(seconds) {
                throw invalid(
                    "liveTrimIdleSeconds \(seconds) is outside 6h...7d: Go keeps an output it returned until the go "
                        + "command ends and its own trim leaves anything used in the last day, so under 6h could take "
                        + "an entry a running build still opens", fix: "--live-trim-idle 24h")
            }
            if let seconds = capIdleSeconds, !Self.capIdleRange.contains(seconds) {
                throw invalid("capIdleSeconds \(seconds) is outside 1h...30d", fix: "--cap-idle 6h")
            }
            if let seconds = intervalSeconds, !Self.intervalRange.contains(seconds) {
                throw invalid("intervalSeconds \(seconds) is outside 30s...24h", fix: "--janitor-interval 5m")
            }
            if let seconds = passBudgetSeconds, !Self.passBudgetRange.contains(seconds) {
                throw invalid("passBudgetSeconds \(seconds) is outside 5s...1h", fix: "--janitor-budget 2m")
            }
            for pattern in protectedScopes ?? [] where !HVFMachineCachePolicy.isValidScopePattern(pattern) {
                throw invalid(
                    "protectedScopes entry '\(pattern)' must be a scope name or a scope-name prefix ending in '*'",
                    fix: "--protect-scopes main,release-*")
            }
            for (scope, o) in scopes ?? [:] {
                guard HVFMachineCachePolicy.isValidScope(scope) else {
                    throw invalid(
                        "scopes key '\(scope)' must match ^[a-z0-9][a-z0-9_-]{0,62}$", fix: "--scope-cap main=10g")
                }
                if let p = o.priority, !Self.priorityRange.contains(p) {
                    throw invalid(
                        "scopes.\(scope).priority \(p) is outside -100...100", fix: "--scope-priority \(scope)=0")
                }
                if let cap = o.capBytes, cap < Self.minCapBytes {
                    throw invalid(
                        "scopes.\(scope).capBytes \(size(cap)) is below 64 MiB", fix: "--scope-cap \(scope)=1g")
                }
            }
            for (kind, o) in tools ?? [:] {
                guard HVFMachineCachePolicy.toolKinds.contains(kind) else {
                    throw invalid(
                        "tools key '\(kind)' is not a cache kind (\(HVFMachineCachePolicy.toolKinds.joined(separator: ", ")))",
                        fix: "--tool-cap gobuild=20g")
                }
                if let cap = o.capBytes, cap < Self.minCapBytes {
                    throw invalid("tools.\(kind).capBytes \(size(cap)) is below 64 MiB", fix: "--tool-cap \(kind)=1g")
                }
                if o.liveTrim == true, !Self.liveTrimKinds.contains(kind) {
                    throw invalid(
                        "tools.\(kind).liveTrim: \(kind) cannot be trimmed while a container uses it (its tool reads "
                            + "the store in place); only gobuild can", fix: "--tool-live-trim \(kind)=default")
                }
            }
        }

        // MARK: Effective values

        public var effectiveLiveTrim: Bool { liveTrim ?? false }
        public var effectiveCapIdleSeconds: Int { capIdleSeconds ?? Self.defaultCapIdleSeconds }
        public var effectiveLiveTrimIdleSeconds: Int { liveTrimIdleSeconds ?? Self.defaultLiveTrimIdleSeconds }
        public var effectiveIntervalSeconds: Int { intervalSeconds ?? Self.defaultIntervalSeconds }
        public var effectivePassBudgetSeconds: Int { passBudgetSeconds ?? Self.defaultPassBudgetSeconds }
        public var effectiveLowWaterPct: Int { lowWaterPct ?? Self.defaultLowWaterPct }
    }

    /// `eviction` as the guest applies it: the defaults where nothing is set.
    public var effectiveEviction: Eviction { eviction ?? Eviction() }

    /// One knob of the eviction policy as `cache policy` shows it: its
    /// machine.json key, the CLI flag that sets it, the value in force and
    /// whether that is the default or set in machine.json.
    public struct EvictionSetting: Codable, Sendable, Equatable {
        public var key: String
        public var flag: String
        public var value: String
        public var source: String
        public var meaning: String
    }

    /// Every eviction knob in force, the top-level ones (ceiling, floor,
    /// age) first.
    public var evictionSettings: [EvictionSetting] {
        let e = effectiveEviction
        let size = HVFMachineCacheEvictionText.size
        let duration = HVFMachineCacheEvictionText.duration
        func row(_ key: String, _ flag: String, _ value: String, set: Bool, _ meaning: String) -> EvictionSetting {
            EvictionSetting(
                key: key, flag: flag, value: value, source: set ? "machine.json" : "default", meaning: meaning)
        }
        var rows = [
            row(
                "maxBytes", "--max-bytes", maxBytes.map(size) ?? "none", set: maxBytes != nil,
                "the ceiling on the stores' total; a pass over it trims them to the low water"),
            row(
                "minFreeBytes", "--min-free-bytes", minFreeBytes.map(size) ?? "5% of the cache disk, at least 2 GiB",
                set: minFreeBytes != nil, "the floor: below it the janitor starts on its own (pressure critical)"),
            row(
                "maxAgeDays", "--max-age-days", maxAgeDays.map { "\($0)d" } ?? "none", set: maxAgeDays != nil,
                "units unused for longer are evicted whole"),
        ]
        let unitCap: String
        if let bytes = e.unitCapBytes {
            unitCap = size(bytes)
        } else if let pct = e.unitCapPct {
            unitCap = pct == 0 ? "none" : "\(pct)% of the budget"
        } else {
            unitCap = "\(Eviction.defaultUnitCapPct)% of the budget"
        }
        rows += [
            row(
                "eviction.unitCapPct / unitCapBytes", "--unit-cap", unitCap,
                set: e.unitCapPct != nil || e.unitCapBytes != nil,
                "no single unit holds more; the budget is maxBytes, else the cache disk less its floor"),
            row(
                "eviction.lowWaterPct", "--low-water", "\(e.effectiveLowWaterPct)% of maxBytes",
                set: e.lowWaterPct != nil, "what a pass over the ceiling trims the stores to"),
            row(
                "eviction.targetFreeBytes", "--target-free",
                e.targetFreeBytes.map(size) ?? "auto (the floor again, at most a tenth of the disk, above it)",
                set: e.targetFreeBytes != nil, "what a pass started below the floor frees up to (pressure warn below)"),
            row(
                "eviction.liveTrim", "--live-trim", e.effectiveLiveTrim ? "on" : "off", set: e.liveTrim != nil,
                "experimental: in-use Go build caches give up entries nobody used within the idle age, where "
                    + "writers bound to the store hold them, never through copy-on-write views (off: they stay "
                    + "whole while held, pinned)"),
            row(
                "eviction.liveTrimIdleSeconds", "--live-trim-idle", duration(e.effectiveLiveTrimIdleSeconds),
                set: e.liveTrimIdleSeconds != nil, "how long an entry must have gone unused for a live trim"),
            row(
                "eviction.capIdleSeconds", "--cap-idle", duration(e.effectiveCapIdleSeconds),
                set: e.capIdleSeconds != nil,
                "how long a unit that cannot be trimmed entry by entry must be unused before its cap evicts it"),
            row(
                "eviction.intervalSeconds", "--janitor-interval", duration(e.effectiveIntervalSeconds),
                set: e.intervalSeconds != nil, "how often the janitor runs a pass on its own"),
            row(
                "eviction.passBudgetSeconds", "--janitor-budget", duration(e.effectivePassBudgetSeconds),
                set: e.passBudgetSeconds != nil, "how long one pass may run before it reports what it left"),
            row(
                "eviction.protectedScopes", "--protect-scopes",
                (e.protectedScopes ?? []).isEmpty ? "none" : (e.protectedScopes ?? []).joined(separator: ","),
                set: !(e.protectedScopes ?? []).isEmpty, "scopes no pass evicts or trims"),
        ]
        for (scope, o) in (e.scopes ?? [:]).sorted(by: { $0.key < $1.key }) {
            if let cap = o.capBytes {
                rows.append(
                    row("eviction.scopes.\(scope).capBytes", "--scope-cap", size(cap), set: true, "the scope's own cap")
                )
            }
            if let p = o.priority {
                rows.append(
                    row(
                        "eviction.scopes.\(scope).priority", "--scope-priority", "\(p)", set: true,
                        "lower goes first when a pass must free space"))
            }
        }
        for (kind, o) in (e.tools ?? [:]).sorted(by: { $0.key < $1.key }) {
            if let cap = o.capBytes {
                rows.append(
                    row(
                        "eviction.tools.\(kind).capBytes", "--tool-cap", size(cap), set: true,
                        "the cap of each \(kind) unit"))
            }
            if let live = o.liveTrim {
                rows.append(
                    row(
                        "eviction.tools.\(kind).liveTrim", "--tool-live-trim", live ? "on" : "off", set: true,
                        "live trim for \(kind) units"))
            }
        }
        return rows
    }
}

/// Sizes and durations as `cache policy` and validation messages say them.
public enum HVFMachineCacheEvictionText {
    public static func size(_ bytes: UInt64) -> String {
        if bytes >= 1 << 30, bytes % (1 << 30) == 0 { return "\(bytes >> 30) GiB" }
        if bytes >= 1 << 30 { return String(format: "%.1f GiB", Double(bytes) / Double(1 << 30)) }
        if bytes >= 1 << 20 { return String(format: "%.0f MiB", Double(bytes) / Double(1 << 20)) }
        return "\(bytes) B"
    }

    /// 6h, 90m, 45s.
    /// Whole days from two on (`7d`); a day is `24h`, as the flags and docs
    /// write the idle age.
    public static func duration(_ seconds: Int) -> String {
        if seconds >= 2 * 86400, seconds % 86400 == 0 { return "\(seconds / 86400)d" }
        if seconds >= 3600, seconds % 3600 == 0 { return "\(seconds / 3600)h" }
        if seconds >= 60, seconds % 60 == 0 { return "\(seconds / 60)m" }
        return "\(seconds)s"
    }
}
