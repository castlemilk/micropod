import Foundation
import MicropodCore
import MicropodRuntime

/// Unified `micropod cache …` CLI for live cache visibility, cross-scope
/// deduplication sampling, container cache diagnosis, lock-safe LRU/partial
/// pruning, and L0/L1/proxy/budget policy management.
///
/// Dispatched before `Services` resolution — requires zero Apple `container`
/// dependency and talks directly to the running HVF machine (or CI worker)
/// Docker socket.
enum CacheCommands {
    static let helpText = """
        micropod cache — Unified dependency & build cache visibility, pruning, and fleet policy

        Usage:
          micropod cache status [--json]
                                    Summary of L0/L1 disk usage, budget utilization, the cache
                                    disk's pressure (ok, warn, critical; what a pass could free
                                    now and what is pinned), what the janitor last did and when
                                    it runs next, units over their cap, eviction telemetry, and
                                    the units the crash fence discarded or kept at engine start
          micropod cache recommendations [--json]
                                    Live acceleration score, active accelerators, runtime/toolchain
                                    version alignment matrix across builds, and prioritized
                                    recommendations to boost cache reuse and cut CI latency
          micropod cache pressure [--measure] [--json]
                                    The cache disk's pressure alone, cheaply: its free space now
                                    against the floor and the low-water target, and (as last
                                    measured, or now with --measure) what a pass could free and
                                    what is pinned and why; stuck says nothing can free enough
          micropod cache ls [--scope S] [--json]
                                    Per-scope & per-tool sizes, file counts, layer (L0/L1),
                                    last-used age, live lock (in-use), crash-fence (dirty),
                                    over-cap and protected status
          micropod cache explain <container> | <scope>/<unit> [--json]
                                    Explain why each tool cache attached or skipped on a container
                                    (with actionable hints for skips), or why a unit (such as
                                    myproject/gobuild) is or is not evictable now: in use, live
                                    trim and its holders, dirty, protected, its cap and age
          micropod cache dedupe [--buckets N] [--json]
                                    Sample cross-scope Go build-cache duplication (default 16/256
                                    buckets) and estimate recoverable bytes
          micropod cache prune [--scope S] [--tool T] [--older-than 14d|6h|30m]
                               [--target 20g] [--partial on|off] [--dry-run] [--json]
          micropod cache prune [--scope S] [--tool T] [--unit U] [--target 20g]
                               [--target-free 12g] [--no-live] [--dry-run] [--json]
                                    Frees space as the janitor would, to a target: --target for
                                    the stores' total (--max-bytes is the same), --target-free
                                    for the cache disk's free space, and never more than the
                                    target takes; units over their cap first, least recently
                                    used next, a scope of lower priority first. With no target,
                                    evicts every unit --scope/--tool name. --target-free, --unit
                                    and --no-live make a trim, which needs a target and an
                                    engine that takes trims. A unit in use is never evicted
                                    and, with live trim off (the default; it is experimental),
                                    never trimmed: it goes once its containers release it
                                    (--no-live keeps it whole either way). Never touches a
                                    protected scope or a unit the
                                    crash fence has marked. --dry-run lists what would go and
                                    what stays and why
          micropod cache reclaim [--system] [--budget 2m] [--json]
                                    Gives the Mac back the space the caches freed: the machine's
                                    disks are sparse files on the Mac, and a block the engine
                                    frees stays allocated there until it is discarded. Discards
                                    (FITRIM) the free blocks of the cache disk, and with --system
                                    of the OS disk too, then prints one line per disk and the
                                    total. Safe: only blocks the filesystem reports free are
                                    discarded, and no cache is evicted. Runs for at most --budget
                                    (the default and the most: the janitor's pass budget); a disk
                                    it does not finish is resumed by the next reclaim. The
                                    janitor does it by itself only when the machine opts in
                                    (machine.json kernelArguments mp.cache_reclaim=auto: once
                                    passes have freed 1 GiB, at most every 10 min, for 30 s)
          micropod cache policy [show] [--mode auto|off] [--default-scope S|none]
                                [--allow-scopes a,b*] [--tools go,npm,…|all]
                                [--share-l0 on|off] [--go-proxy URL|off]
                                [--npm-registry URL|off] [--max-bytes SIZE|off]
                                [--max-age-days N|off] [--min-free-bytes SIZE|off]
                                [--default-trust trusted|untrusted] [--proxy-untrusted on|off]
                                [--docker-socket trusted|any] [--default-limits job|none]
                                [--privileged off|host|trusted] [--image-names shared|family]
                                [--prune-anonymous-volumes off|on|DURATION]
                                [--ephemeral-service-tmpfs off|on|SIZE]
                                [--sealed-go-mode off|std|modules]
                                [--sealed-go-add REPO@sha256:…]
                                [--sealed-go-rm REPO@sha256:…]
                                [--go-trimpath on|off] [--pnpm-legacy-env on|off]
                                [--register-buildx on|off]
                                [--unit-cap 50%|SIZE|off|default] [--low-water 90%|default]
                                [--target-free SIZE|auto] [--live-trim on|off|default]
                                [--live-trim-idle 24h|default] [--cap-idle 6h|default]
                                [--janitor-interval 5m|default]
                                [--janitor-budget 2m|default] [--protect-scopes a,b*|none]
                                [--scope-cap S=SIZE|S=off] [--scope-priority S=N|S=default]
                                [--tool-cap KIND=SIZE|KIND=off] [--tool-live-trim KIND=off|KIND=default]
                                    The janitor: --max-bytes is the ceiling on the stores'
                                    total (a pass over it trims them to --low-water of it),
                                    --min-free-bytes the floor on the cache disk's free space
                                    (below it the janitor starts on its own and frees up to
                                    --target-free), --unit-cap the most one unit may hold
                                    (default half the budget; a unit over it is taken to 90%
                                    of it, an idle Go cache losing only entries unused for the
                                    idle age, another kind only once unused for --cap-idle,
                                    default 6h), --live-trim whether in-use Go build caches give
                                    up entries unused for --live-trim-idle (experimental, off by
                                    default, and only for units writers hold bound to the store,
                                    never through copy-on-write views, as every holder is on a
                                    rig with the sealed Go store; idle age 24h, at least 6h),
                                    --janitor-interval and --janitor-budget how
                                    often a pass runs and how long it may take, --protect-scopes
                                    the scopes no pass touches, and per scope or tool kind a cap
                                    or priority. `default` restores a knob's default; `show`
                                    lists each knob, its value and whether it is the default.
                                    A change applies to the running engine within seconds,
                                    without a restart.
                                    View or hot-update machine cache policy (L0 sharing, rig
                                    depproxy wiring, janitor budgets, tool selection, and the
                                    trust tier of containers that name none); --docker-socket any
                                    lets a container of any tier that binds docker.sock have
                                    its own family-scoped Docker socket (a shared-engine rig);
                                    --image-names family gives each job family image names of
                                    its own, so no job writes a tag the machine's owner runs;
                                    --default-limits none gives a container that names no limit
                                    no CPU quota and the machine's memory, not 1 CPU and 1 GiB;
                                    --privileged host lets the machine's own Docker socket create
                                    privileged containers (kind, docker-in-docker), trusted also
                                    a trusted job's socket (off, the default: refused everywhere);
                                    --prune-anonymous-volumes on (1h) or a duration such as 6h has
                                    the engine remove an anonymous volume no container has
                                    referenced for that long (off, the default: kept until
                                    docker volume prune, as Docker keeps them);
                                    --ephemeral-service-tmpfs on (4g) or SIZE backs ephemeral
                                    postgres/redis/valkey/mongo/rabbitmq/clickhouse anonymous
                                    volumes with a bounded in-memory tmpfs pool (off by default)

        Target resolution: uses MICROPOD_HVF_ROOT (~/.micropod/hvf) by default, or falls back
        to a running CI worker socket (MICROPOD_CI_HOME) when no HVF machine is serving.
        """

    static func route(_ argv: [String]) -> (args: [String], json: Bool)? {
        var args = argv
        let json = args.contains("--json")
        args.removeAll { $0 == "--json" || $0 == "--no-color" }
        if let index = args.firstIndex(of: "--cli"), index + 1 < args.count {
            args.removeSubrange(index...index + 1)
        }
        guard args.first == "cache" else { return nil }
        return (Array(args.dropFirst()), json)
    }

    static func main(_ args: [String], json: Bool) async -> Int32 {
        let environment = ProcessInfo.processInfo.environment
        let client = HVFMachineClient(environment: environment)
        let sub = args.first ?? "status"
        let rest = Array(args.dropFirst())
        do {
            switch sub {
            case "help", "--help", "-h":
                print(helpText)
                return ExitCode.ok
            case "policy":
                try MachineCommands.cache(["policy"] + rest, client: client, json: json)
                return ExitCode.ok
            case "status":
                _ = try parseArgs(rest, boolFlags: [], valueFlags: [], commandName: "cache status")
                try await handleStatus(client: client, environment: environment, json: json)
                return ExitCode.ok
            case "recommendations", "recommend", "recs", "accelerate":
                _ = try parseArgs(rest, boolFlags: [], valueFlags: [], commandName: "cache recommendations")
                try await handleRecommendations(client: client, environment: environment, json: json)
                return ExitCode.ok
            case "pressure":
                try await handlePressure(rest, client: client, environment: environment, json: json)
                return ExitCode.ok
            case "ls", "list":
                try await handleList(rest, client: client, environment: environment, json: json)
                return ExitCode.ok
            case "explain":
                try await handleExplain(rest, client: client, environment: environment, json: json)
                return ExitCode.ok
            case "dedupe":
                try await handleDedupe(rest, client: client, environment: environment, json: json)
                return ExitCode.ok
            case "prune":
                try await handlePrune(rest, client: client, environment: environment, json: json)
                return ExitCode.ok
            case "reclaim":
                try await handleReclaim(rest, client: client, environment: environment, json: json)
                return ExitCode.ok
            default:
                FileHandle.standardError.write(
                    Data("usage: unknown cache subcommand '\(sub)' — run `micropod cache --help`\n".utf8))
                return ExitCode.usage
            }
        } catch let error as UsageError {
            FileHandle.standardError.write(Data("usage: \(error.message)\n".utf8))
            return ExitCode.usage
        } catch {
            FileHandle.standardError.write(Data("error: \(errorMessage(error))\n".utf8))
            return ExitCode.failure
        }
    }

    /// Resolves the live Docker socket for cache queries: prefers the HVF
    /// machine socket, falling back to an active CI worker socket.
    private static func resolveClient(_ client: HVFMachineClient, environment: [String: String]) -> HVFMachineClient {
        if FileManager.default.fileExists(atPath: client.layout.dockerSocket.path) {
            return client
        }
        var ciEnv = environment
        ciEnv["MICROPOD_CI_ENGINE"] = ciEnv["MICROPOD_CI_ENGINE"] ?? "containerd"
        let worker = CIWorker(environment: ciEnv)
        if FileManager.default.fileExists(atPath: worker.dockerSocket.path) {
            // Point a lightweight HVFMachineLayout at the CI worker directory so
            // dockerSocket maps cleanly when only a CI worker is active.
            let ciSock = worker.dockerSocket
            let layout = HVFMachineLayout(root: ciSock.deletingLastPathComponent(), dockerSocketOverride: ciSock)
            return HVFMachineClient(layout: layout, environment: environment)
        }
        return client
    }

    private static func handleStatus(client: HVFMachineClient, environment: [String: String], json: Bool) async throws {
        let active = resolveClient(client, environment: environment)
        let inspection = try await active.cacheInspection(includeStats: true)
        if json {
            try printJSON(inspection)
            return
        }
        let totals = inspection.totals
        let pol = inspection.policy
        print(
            "CACHE ROOT:  \(inspection.root) (mount=\(inspection.mountPoint)\(pol?.sharedL0 == true ? ", L0=\(inspection.mountL0Point ?? "/micropod/cache-l0")" : ""))"
        )
        if let line = cacheDiskLine(inspection) {
            print("CACHE DISK:  \(line)")
        }
        if let pol {
            var extras: [String] = []
            if pol.sharedL0 { extras.append("shared-L0=on") }
            if let gp = pol.goProxy { extras.append("GOPROXY=\(gp)") }
            if let nr = pol.npmRegistry { extras.append("npm_registry=\(nr)") }
            let extraStr = extras.isEmpty ? "" : " [" + extras.joined(separator: ", ") + "]"
            print("POLICY:      \(pol.summary) (digest \(inspection.policyDigest))\(extraStr)")
        }
        if let totals {
            let dirty = totals.dirtyCount.map { ", \($0) dirty" } ?? ""
            let uppers = totals.viewUpperBytes.map { $0 > 0 ? ", \(formatBytes($0)) more in views' uppers" : "" } ?? ""
            print(
                "USAGE:       \(formatBytes(totals.totalBytes)) across \(totals.unitCount) unit(s) in \(totals.scopeCount) scope(s) "
                    + "(\(totals.totalFiles) files, \(totals.inUseCount) in-use\(dirty)\(uppers))")
            print(
                "LAYERS:      L0 (verified artifacts) = \(formatBytes(totals.l0Bytes)) | "
                    + "L1 (build artifacts) = \(formatBytes(totals.l1Bytes))")
        }
        if let budget = inspection.budget {
            let maxStr = budget.maxBytes > 0 ? formatBytes(budget.maxBytes) : "unbounded"
            let pctStr = budget.utilizationPct.map { String(format: " (%.1f%%)", $0) } ?? ""
            let ageStr = budget.maxAgeDays > 0 ? ", max-age=\(budget.maxAgeDays)d" : ""
            let floorStr = budget.minFreeBytes > 0 ? ", min-free=\(formatBytes(budget.minFreeBytes))" : ""
            print("BUDGET:      ceiling=\(maxStr)\(pctStr)\(ageStr)\(floorStr)")
        }
        if let pressure = inspection.pressure {
            for line in pressureLines(pressure) { print("PRESSURE:    \(line)") }
        }
        if let live = inspection.liveTrim { print("LIVE TRIM:   \(liveTrimLine(live))") }
        if let janitor = inspection.janitor {
            print("JANITOR:     \(janitorLine(janitor, now: Int64(Date().timeIntervalSince1970)))")
        }
        for line in overCapLines(inspection.units ?? []) { print("OVER CAP:    \(line)") }
        if let ev = inspection.evictions {
            let reason = ev.lastSweepReason.map { " last=\($0)" } ?? ""
            print(
                "EVICTIONS:   \(ev.evictions) sweep(s), freed \(formatBytes(ev.evictedBytes)) "
                    + "(\(ev.evictedUnits) units, \(ev.evictedFiles) files)\(reason)")
        }
        if let line = recoveryLine(inspection) {
            print("RECOVERY:    \(line)")
        }
        for line in sealedLines(inspection.sealed) {
            print("SEALED GO:   \(line)")
        }
    }

    private static func handleRecommendations(
        client: HVFMachineClient, environment: [String: String], json: Bool
    ) async throws {
        let active = resolveClient(client, environment: environment)
        let report = try await active.recommendations()
        if json {
            try printJSON(report)
            return
        }
        for line in recommendationLines(report) {
            print(line)
        }
    }

    static func recommendationLines(_ report: HVFRecommendationsReport) -> [String] {
        var lines: [String] = []
        let activeCount = report.activeAccelerators.filter { $0.status == "active" }.count
        lines.append(
            "ACCELERATION SCORE: \(report.score)/100  (\(activeCount)/\(report.activeAccelerators.count) accelerators active, "
                + "\(report.recommendations.count) recommendation(s))")
        if !report.activeAccelerators.isEmpty {
            lines.append("")
            lines.append("ACTIVE ACCELERATORS:")
            for acc in report.activeAccelerators {
                let tag: String
                switch acc.status {
                case "active": tag = "[ON ] "
                case "partial": tag = "[MIX] "
                default: tag = "[OFF] "
                }
                lines.append("  \(tag)\(padRight(acc.title, 26)) \(acc.detail)")
            }
        }
        if !report.versionGroups.isEmpty {
            lines.append("")
            lines.append("VERSION ALIGNMENT:")
            for grp in report.versionGroups {
                let status =
                    grp.fragmented ? "CONSOLIDATE -> \(grp.dominantVersion)" : "ALIGNED (\(grp.dominantVersion))"
                let breakdown = grp.versions.prefix(4).map { "\($0.version) (\($0.count))" }.joined(separator: ", ")
                lines.append("  \(padRight(grp.ecosystem, 14)) \(padRight(status, 30)) \(breakdown)")
            }
        }
        lines.append("")
        if report.recommendations.isEmpty {
            lines.append("RECOMMENDATIONS: none — this rig is tuned for maximum reuse.")
            return lines
        }
        lines.append("RECOMMENDATIONS:")
        for rec in report.recommendations {
            let badge = "[\(rec.impact.uppercased())/\(rec.category)]"
            lines.append("  \(badge) \(rec.title)")
            lines.append("    \(rec.summary)")
            lines.append("    Now: \(rec.current)  ->  Target: \(rec.recommended)")
            if let evidence = rec.evidence, !evidence.isEmpty {
                lines.append("    Signals: \(evidence.joined(separator: " | "))")
            }
            if let cmd = rec.command, !cmd.isEmpty {
                lines.append("    Run: \(cmd)")
            }
        }
        return lines
    }

    /// The sealed Go build store: its mode and budget, then one line per
    /// toolchain key. Nothing for a guest that predates it.
    static func sealedLines(_ sealed: HVFSealedGoReport?) -> [String] {
        guard let sealed else { return [] }
        var head = sealed.mode
        if let why = sealed.modulesWhyNot, !why.isEmpty { head += " (runs as std: \(why))" }
        if let used = sealed.usedBytes, let max = sealed.maxBytes {
            head += ", \(formatBytes(used)) of \(formatBytes(max))"
            if let held = sealed.heldBytes, held > 0 { head += " (\(formatBytes(held)) held by running views)" }
        }
        head += ", queue \(sealed.queueDepth ?? 0)"
        if let running = sealed.running { head += ", seeding \(running)" }
        if let metacopy = sealed.overlay?["metacopy"] { head += ", overlay metacopy=\(metacopy)" }
        var lines = [head]
        for key in sealed.keys ?? [] {
            var parts = [String(key.key.prefix(12)) + (key.pinned ? "" : " (not pinned)")]
            if let go = key.goVersion { parts.append(go) }
            for name in ["std", "mod"] {
                guard let series = key.series?[name], let current = series.current, !current.isEmpty else { continue }
                var p = "\(name) \(current)"
                if let files = series.files, let bytes = series.bytes {
                    p += " (\(files) files, \(formatBytes(bytes)))"
                }
                let held = (series.held ?? []).filter { $0 != current }
                if !held.isEmpty { p += " + held \(held.joined(separator: ","))" }
                parts.append(p)
            }
            let batches = key.batches ?? []
            let published = batches.filter { $0.status == "published" }.count
            let failed = batches.filter { $0.status == "failed" }.count
            parts.append("\(batches.count) batch(es): \(published) published, \(failed) failed")
            lines.append(parts.joined(separator: "; "))
        }
        return lines
    }

    /// The persistent cache disk's state, or nil when the guest reports none
    /// (a guest that predates it). A disk that should be there but is not
    /// turns shared caches off for the boot.
    static func cacheDiskLine(_ inspection: HVFCacheInspection) -> String? {
        HVFCacheDiskState.summary(inspection.cacheDisk, sharedCachesOff: inspection.sharedCachesOffReason)
    }

    /// What the crash fence did at the engine's start, or nil when it found no
    /// marked unit (or the guest predates the fence).
    static func recoveryLine(_ inspection: HVFCacheInspection) -> String? {
        let discarded = inspection.discardedAtStart ?? []
        let kept = inspection.keptAtStart ?? []
        guard !discarded.isEmpty || !kept.isEmpty else { return nil }
        var parts: [String] = []
        if !discarded.isEmpty {
            parts.append("discarded after an unclean stop: " + discarded.joined(separator: ", "))
        }
        if !kept.isEmpty {
            parts.append("kept after a clean stop: " + kept.joined(separator: ", "))
        }
        return parts.joined(separator: "; ")
    }

    /// The STATE column of `cache ls`.
    static func unitState(_ unit: HVFCacheUnitUsage) -> String {
        var state: String
        switch (unit.inUse, unit.dirty ?? false) {
        case (true, true): state = "in-use,dirty"
        case (true, false): state = "in-use"
        case (false, true): state = "dirty"
        case (false, false): state = "idle"
        }
        if let over = unit.overCapBytes, over > 0 { state += ",over-cap(+\(formatBytes(over)))" }
        if unit.protected == true { state += ",protected" }
        return state
    }

    /// `cache status`'s pressure lines: the state and why, then what a pass
    /// could free and the largest pinned units.
    static func pressureLines(_ p: HVFCachePressure) -> [String] {
        var head =
            "\(p.state)\(p.stuck ? " (stuck)" : "") — \(formatBytes(p.freeBytes)) free of "
            + "\(formatBytes(p.totalBytes)); critical under \(formatBytes(p.criticalFreeBytes)), warn under "
            + "\(formatBytes(p.warnFreeBytes))"
        if let reason = p.reason, !reason.isEmpty { head += "; \(reason)" }
        var lines = [head]
        var split = "reclaimable now \(formatBytes(p.reclaimableBytes)), pinned \(formatBytes(p.pinnedBytes))"
        let reasons = (p.pinnedByReason ?? [:]).sorted { $0.value > $1.value }
        if !reasons.isEmpty {
            split += " (" + reasons.map { "\($0.key) \(formatBytes($0.value))" }.joined(separator: ", ") + ")"
        }
        lines.append(split)
        for pin in (p.pinned ?? []).prefix(3) {
            lines.append(
                "  \(pin.scope)/\(pin.unit) \(formatBytes(pin.bytes)) \(pin.reason)"
                    + (pin.why.map { ": \($0)" } ?? ""))
        }
        return lines
    }

    /// `cache status`'s janitor line: its schedule, its last pass, the last
    /// reclaim of freed space for the Mac and when it runs next.
    static func janitorLine(_ j: HVFCacheJanitorState, now: Int64) -> String {
        var line =
            "every \(HVFMachineCacheEvictionText.duration(Int(j.intervalSeconds))), each pass at most "
            + "\(HVFMachineCacheEvictionText.duration(Int(j.passBudgetSeconds)))"
        if j.running { line += "; a pass runs now" }
        if let last = j.last {
            var pass =
                "; last \(last.trigger) pass \(formatAge(now - last.unix)): freed \(formatBytes(last.freedBytes))"
            if let live = last.liveTrimmedBytes, live > 0 { pass += " (\(formatBytes(live)) live-trimmed)" }
            pass += " in \(last.durationMs) ms"
            if let short = last.shortBytes, short > 0 { pass += ", \(formatBytes(short)) short" }
            if let stopped = last.stoppedBy { pass += ", stopped by its \(stopped)" }
            line += pass
        } else {
            line += "; no pass yet this boot"
        }
        if let reclaim = j.lastReclaim {
            line +=
                "; last reclaim (\(reclaim.trigger)) \(formatAge(now - reclaim.unix)): discarded "
                + "\(formatBytes(reclaim.discardedBytes)) for the Mac to free"
        }
        if let next = j.nextRunUnix { line += "; next in \(formatDuration(max(0, next - now)))" }
        return line
    }

    /// The policy's live-trim setting as `cache status` and `cache pressure`
    /// print it.
    static func liveTrimLine(_ state: String) -> String {
        state == "on"
            ? "on (experimental; only units held by writers bound to the store, never through copy-on-write views)"
            : "\(state) (experimental; in-use units stay whole until their containers release them)"
    }

    /// One line per unit over its cap, largest excess first.
    static func overCapLines(_ units: [HVFCacheUnitUsage]) -> [String] {
        var lines: [String] = []
        let over = units.filter { ($0.overCapBytes ?? 0) > 0 }.sorted {
            ($0.overCapBytes ?? 0) > ($1.overCapBytes ?? 0)
        }
        for u in over {
            var line = "\(u.scope)/\(u.unit) holds \(formatBytes(u.bytes)), "
            line += "\(formatBytes(u.overCapBytes ?? 0)) over its \(formatBytes(u.capBytes ?? 0)) cap"
            if u.inUse {
                if u.liveTrim == true {
                    line += " (in use: live trim on, where its holders allow it)"
                } else {
                    line +=
                        " (in use, pinned until its containers release it; idle CI runners that keep it "
                        + "mounted can be recycled)"
                }
            }
            lines.append(line)
        }
        return lines
    }

    static func formatDuration(_ secs: Int64) -> String {
        if secs < 60 { return "\(secs)s" }
        if secs < 3600 { return "\(secs / 60)m" }
        if secs < 86400 {
            let minutes = secs % 3600 / 60
            return minutes > 0 ? "\(secs / 3600)h\(minutes)m" : "\(secs / 3600)h"
        }
        return "\(secs / 86400)d"
    }

    private static func handlePressure(
        _ args: [String], client: HVFMachineClient, environment: [String: String], json: Bool
    ) async throws {
        let parsed = try parseArgs(args, boolFlags: ["--measure"], valueFlags: [], commandName: "cache pressure")
        guard parsed.positionals.isEmpty else {
            throw UsageError(message: "cache pressure takes no positional arguments")
        }
        let active = resolveClient(client, environment: environment)
        let pressure = try await active.cachePressure(
            measure: parsed.has("--measure"), timeout: parsed.has("--measure") ? .seconds(120) : .seconds(10))
        if json {
            try printJSON(pressure)
            return
        }
        for line in pressureLines(pressure) { print(line) }
        if let live = pressure.liveTrim { print("live trim:  \(liveTrimLine(live))") }
        let age = Int64(Date().timeIntervalSince1970) - pressure.measuredUnix
        print("measured:   the stores \(formatAge(age)) (--measure measures them now)")
    }

    private static func handleList(
        _ args: [String], client: HVFMachineClient, environment: [String: String], json: Bool
    ) async throws {
        let parsed = try parseArgs(args, boolFlags: [], valueFlags: ["--scope"], commandName: "cache ls")
        guard parsed.positionals.isEmpty else {
            throw UsageError(message: "cache ls takes no positional arguments")
        }
        let scopeFilter = parsed.value("--scope")
        let active = resolveClient(client, environment: environment)
        let inspection = try await active.cacheInspection(includeStats: true)
        var units = inspection.units ?? []
        if let scopeFilter {
            units = units.filter { $0.scope == scopeFilter }
        }
        if json {
            try printJSON(units)
            return
        }
        if units.isEmpty {
            if let why = inspection.sharedCachesOffReason {
                print("No cache stores: shared caches are off this boot (\(why)).")
                return
            }
            print("No cache stores found\(scopeFilter.map { " in scope '\($0)'" } ?? "").")
            return
        }
        print(
            "\(padRight("SCOPE", 20)) \(padRight("UNIT", 14)) \(padRight("LAYER", 5)) \(padLeft("SIZE", 10)) \(padLeft("FILES", 8)) \(padRight("LAST USED", 12)) STATE"
        )
        print(String(repeating: "-", count: 80))
        let now = Int64(Date().timeIntervalSince1970)
        for u in units {
            let age = formatAge(now - u.lastUsedUnix)
            let state = unitState(u)
            print(
                "\(padRight(u.scope, 20)) \(padRight(u.unit, 14)) \(padRight(u.layer, 5)) \(padLeft(formatBytes(u.bytes), 10)) \(padLeft(String(u.files), 8)) \(padRight(age, 12)) \(state)"
            )
        }
    }

    private static func handleExplain(
        _ args: [String], client: HVFMachineClient, environment: [String: String], json: Bool
    ) async throws {
        let parsed = try parseArgs(args, boolFlags: [], valueFlags: [], commandName: "cache explain")
        guard parsed.positionals.count == 1 else {
            throw UsageError(message: "usage: micropod cache explain <container> | <scope>/<unit> [--json]")
        }
        let active = resolveClient(client, environment: environment)
        // A container name never has a '/': a unit is scope/unit.
        if let (scope, unit) = unitReference(parsed.positionals[0]) {
            let info = try await active.explainCacheUnit(scope: scope, unit: unit)
            if json {
                try printJSON(info)
                return
            }
            unitExplainLines(info).forEach { print($0) }
            return
        }
        let info = try await active.explainContainerCache(parsed.positionals[0])
        if json {
            try printJSON(info)
            return
        }
        explainLines(info).forEach { print($0) }
    }

    /// `scope/unit` split, or nil for anything else (a container).
    static func unitReference(_ arg: String) -> (String, String)? {
        let parts = arg.split(separator: "/", omittingEmptySubsequences: false)
        guard parts.count == 2, !parts[0].isEmpty, !parts[1].isEmpty else { return nil }
        return (String(parts[0]), String(parts[1]))
    }

    /// `cache explain <scope>/<unit>`'s text.
    static func unitExplainLines(_ info: HVFCacheUnitExplain) -> [String] {
        let u = info.usage
        var out = [
            "UNIT:      \(u.scope)/\(u.unit) (\(u.layer), \(formatBytes(u.bytes)), \(u.files) files, last used "
                + "\(formatAge(Int64(Date().timeIntervalSince1970) - u.lastUsedUnix)))",
            "STATE:     \(unitState(u))",
            "EVICTABLE: \(info.evictable) — \(info.summary)",
        ]
        let live = info.liveTrim
        var liveLine =
            "LIVE TRIM: \(live.kind ? "the kind allows it" : "the kind does not allow it") — \(live.kindWhy)"
        if live.kind {
            liveLine +=
                live.policy
                ? "; on, for entries unused for \(HVFMachineCacheEvictionText.duration(Int(live.idleSeconds)))"
                : "; off: \(live.policyWhy ?? "")"
        }
        out.append(liveLine)
        if let gate = live.gate {
            var holders = "HOLDERS:   \(gate.holders)"
            var kinds: [String] = []
            if let d = gate.direct, d > 0 { kinds.append("\(d) bound to the store") }
            if let v = gate.views, v > 0 { kinds.append("\(v) copy-on-write view(s)") }
            if let r = gate.readOnly, r > 0 { kinds.append("\(r) read-only") }
            if let f = gate.foreign, f > 0 { kinds.append("\(f) in another process") }
            if !kinds.isEmpty { holders += " (" + kinds.joined(separator: ", ") + ")" }
            holders += gate.ok ? "; a live trim may run" : "; no live trim: \(gate.why ?? "")"
            out.append(holders)
        }
        if let cold = u.coldBytes, live.kind {
            out.append("COLD:      \(formatBytes(cold)) unused for the live-trim idle age")
        }
        if let upper = u.viewUpperBytes, upper > 0 {
            out.append(
                "UPPERS:    \(formatBytes(upper)) in its views' uppers, apart from the store: new entries that reach "
                    + "it when each container exits; no pass frees them")
        }
        if let cap = u.capBytes, cap > 0 {
            out.append(
                "CAP:       \(formatBytes(cap)) (\(info.capFrom ?? "policy"))"
                    + ((u.overCapBytes ?? 0) > 0 ? ", \(formatBytes(u.overCapBytes ?? 0)) over" : ""))
        }
        if info.priority != 0 { out.append("PRIORITY:  \(info.priority) (lower goes first)") }
        for reason in info.reasons { out.append("  - \(reason)") }
        return out
    }

    /// `cache explain`'s text: the plan's scope, trust tier and where it came
    /// from, the dependency proxy decisions, and each tool as the latest
    /// start applied it, a store it only reads included.
    static func explainLines(_ info: HVFContainerCacheExplain) -> [String] {
        var out = [
            "CONTAINER: \(info.containerName) (\(String(info.containerId.prefix(12)))) [\(info.state)]",
            "IMAGE:     \(info.image)",
        ]
        guard let cache = info.cache else {
            return out + ["CACHE:     no MicropodCache plan recorded on this container"]
        }
        let scope = cache.scope?.isEmpty == false ? cache.scope! : "(none)"
        out.append("SCOPE:     \(scope)  UID=\(cache.uid ?? 0)  GID=\(cache.gid ?? 0)  HOME=\(cache.home ?? "/")")
        let from = cache.trustFrom.map { " (\($0): \(trustFromHint($0)))" } ?? ""
        let reads =
            cache.effectiveTrust == "trusted"
            ? "writes the stores it uses"
            : "only reads the stores: its writes go to copy-on-write views that leave with the container"
        out.append("TRUST:     \(cache.effectiveTrust) — \(reads)\(from)")
        if let digest = cache.policyDigest, !digest.isEmpty {
            // `cache status` prints the digest in force now; a different one
            // here means the plan predates the latest policy change.
            out.append("POLICY:    digest \(digest) — the cache policy this container's plan was decided under")
        }
        if let proxy = cache.proxy, !proxy.isEmpty {
            for kind in HVFMachineCachePolicy.toolKinds {
                guard let why = proxy[kind] else { continue }
                out.append("PROXY:     \(padRight(kind, 6)) \(why) — \(proxyHint(why))")
            }
        }
        if let reason = cache.reason, !reason.isEmpty {
            return out + ["PLAN OFF:  \(reason) — \(skipHint(reason))"]
        }
        guard let tools = cache.tools, !tools.isEmpty else {
            return out + ["TOOLS:     none"]
        }
        out.append("")
        out.append(
            "\(padRight("TOOL", 12)) \(padRight("LAYER", 5)) \(padRight("STATUS", 8)) \(padRight("SCOPE", 14)) DETAIL")
        out.append(String(repeating: "-", count: 78))
        for kind in HVFMachineCachePolicy.toolKinds {
            guard let st = tools[kind] else { continue }
            let layer = st.layer ?? (kind == "gobuild" || kind == "golangcilint" || kind == "sccache" ? "L1" : "L0")
            let sc = st.scope ?? scope
            if st.mode == "skipped" {
                let r = st.reason ?? "skipped"
                out.append(
                    "\(padRight(kind, 12)) \(padRight(layer, 5)) \(padRight("skipped", 8)) \(padRight("-", 14)) \(r) — \(skipHint(r))"
                )
            } else if let access = st.access, !access.isEmpty {
                // Attached, but the store is only read: nothing written there warms it.
                let detail = "\(st.mode) -> \(st.path ?? "") [\(access): \(accessHint(access))]"
                out.append(
                    "\(padRight(kind, 12)) \(padRight(layer, 5)) \(padRight("reads", 8)) \(padRight(sc, 14)) \(detail)")
            } else {
                let detail = "\(st.mode) -> \(st.path ?? "")"
                out.append(
                    "\(padRight(kind, 12)) \(padRight(layer, 5)) \(padRight("attached", 8)) \(padRight(sc, 14)) \(detail)"
                )
            }
        }
        return out
    }

    static func trustFromHint(_ from: String) -> String {
        switch from {
        case "policy-default": return "no io.micropod.cache.trust label, so the machine policy's defaultTrust"
        case "label": return "the container's io.micropod.cache.trust or .readonly setting"
        case "claim-refused":
            return
                "it claimed trusted, which under an untrusted default only a label on the machine's Docker socket may "
                + "(`micropod cache policy --default-trust`)"
        case "creator": return "created from inside another container, so never more trusted than that container"
        case "legacy-policy-default": return "an older engine's plan, read under an untrusted default"
        default: return from
        }
    }

    static func proxyHint(_ why: String) -> String {
        switch why {
        case "injected": return "the machine policy's dependency proxy is set in the container"
        case "reader-tier": return "untrusted and read-only containers get none (`--proxy-untrusted on` changes it)"
        case "request-env": return "the container or its image sets the variable, or names config files of its own"
        case "npmrc-registry": return "an .npmrc of the project, a mount or the image sets the registry"
        case "goenv-proxy": return "a go env file (`go env -w`) of a mount or the image sets GOPROXY"
        case "proxy-unreachable": return "the proxy did not answer its health check at create or at the latest start"
        default: return why
        }
    }

    static func accessHint(_ access: String) -> String {
        switch access {
        case "copy-on-write": return "its writes go with the container"
        case "read-only": return "bound read-only"
        default: return access
        }
    }

    private static func handleDedupe(
        _ args: [String], client: HVFMachineClient, environment: [String: String], json: Bool
    ) async throws {
        let parsed = try parseArgs(args, boolFlags: [], valueFlags: ["--buckets"], commandName: "cache dedupe")
        guard parsed.positionals.isEmpty else {
            throw UsageError(message: "cache dedupe takes no positional arguments")
        }
        let buckets = parsed.intValue("--buckets", default: 16)
        guard (1...256).contains(buckets) else {
            throw UsageError(message: "cache dedupe: --buckets must be between 1 and 256")
        }
        let active = resolveClient(client, environment: environment)
        let sample = try await active.cacheDedupe(buckets: buckets)
        if json {
            try printJSON(sample)
            return
        }
        print(
            "SCOPES SAMPLED:  \(sample.scopesSampled.isEmpty ? "(none)" : sample.scopesSampled.joined(separator: ", "))"
        )
        print("BUCKETS SAMPLED: \(sample.bucketsSampled) / 256")
        print(
            "OBJECTS:         \(sample.totalObjects) total, \(sample.uniqueObjects) unique, \(sample.duplicateObjects) duplicate"
        )
        print(
            "DUPLICATE BYTES: \(formatBytes(sample.duplicateBytes)) sampled (~ \(formatBytes(sample.estimatedFullDuplicateBytes)) estimated across all 256 buckets)"
        )
        if sample.duplicateObjects > 0 {
            print(
                "HINT:            consolidate trusted Go build scopes or enable --share-l0 on to eliminate duplication")
        }
    }

    /// `cache prune`'s request. The command prunes unless `--dry-run` is
    /// given, and says which on the wire every time (`dryRun` is always
    /// sent), so it never depends on what the receiving end assumes when
    /// the field is missing — the API routes assume a dry run.
    static let pruneValueFlags: Set<String> = [
        "--scope", "--tool", "--unit", "--older-than", "--max-bytes", "--target", "--target-free", "--partial",
    ]

    private static func parsePrune(_ args: [String]) throws -> ParsedArgs {
        let parsed = try parseArgs(
            args, boolFlags: ["--dry-run", "--no-live"], valueFlags: pruneValueFlags, commandName: "cache prune")
        guard parsed.positionals.isEmpty else {
            throw UsageError(message: "cache prune takes no positional arguments")
        }
        if parsed.value("--max-bytes") != nil, parsed.value("--target") != nil {
            throw UsageError(message: "cache prune: --target and --max-bytes are the same target; give one")
        }
        return parsed
    }

    private static func storesTarget(_ parsed: ParsedArgs) throws -> UInt64? {
        guard let raw = parsed.value("--max-bytes") ?? parsed.value("--target") else { return nil }
        return try MachineCommands.parseCacheSizeBytes(
            raw, flag: parsed.value("--target") != nil ? "--target" : "--max-bytes")
    }

    /// `cache prune`'s request when it names none of the trim flags
    /// (`--target-free`, `--unit`, `--no-live`): a prune, which every engine
    /// reads alike. The command prunes unless `--dry-run` is given, and says
    /// which on the wire every time.
    static func pruneRequest(_ args: [String]) throws -> HVFCachePruneRequest {
        let parsed = try parsePrune(args)
        var req = HVFCachePruneRequest(
            scope: parsed.value("--scope"),
            tool: parsed.value("--tool"),
            dryRun: parsed.has("--dry-run"),
            reason: "cli-prune")
        if let raw = parsed.value("--older-than") {
            req.olderThanSecs = try parseDurationSeconds(raw)
        }
        req.maxBytes = try storesTarget(parsed)
        if let raw = parsed.value("--partial") {
            switch raw.lowercased() {
            case "on", "true", "yes", "1": req.partialGoBuild = true
            case "off", "false", "no", "0": req.partialGoBuild = false
            default: throw UsageError(message: "cache prune: --partial wants on or off, got '\(raw)'")
            }
        }
        return req
    }

    /// `cache prune`'s request when it names a trim flag (`--target-free`,
    /// `--unit`, `--no-live`): a trim (`POST /micropod/caches/trim`), which
    /// needs a target and an engine that names the `trim` feature; nil
    /// otherwise.
    static func trimRequest(_ args: [String]) throws -> HVFCacheTrimRequest? {
        let parsed = try parsePrune(args)
        guard parsed.value("--target-free") != nil || parsed.value("--unit") != nil || parsed.has("--no-live") else {
            return nil
        }
        for flag in ["--older-than", "--partial"] where parsed.value(flag) != nil {
            throw UsageError(
                message: "cache prune: \(flag) is a prune's; --target-free, --unit and --no-live make a trim to a "
                    + "target, which takes --scope, --tool, --unit, --target and --target-free")
        }
        var req = HVFCacheTrimRequest(
            scope: parsed.value("--scope"), tool: parsed.value("--tool"), dryRun: parsed.has("--dry-run"),
            reason: "cli-trim")
        if let raw = parsed.value("--unit") {
            // scope/unit names both.
            if let (scope, unit) = unitReference(raw) {
                if let named = req.scope, named != scope {
                    throw UsageError(message: "cache prune: --unit \(raw) names scope \(scope), --scope says \(named)")
                }
                req.scope = scope
                req.unit = unit
            } else {
                req.unit = raw
            }
        }
        if parsed.has("--no-live") { req.live = false }
        req.maxBytes = try storesTarget(parsed)
        if let raw = parsed.value("--target-free") {
            req.targetFreeBytes = try MachineCommands.parseCacheSizeBytes(raw, flag: "--target-free")
        }
        guard req.maxBytes != nil || req.targetFreeBytes != nil else {
            throw UsageError(
                message: "cache prune: a trim (--unit, --no-live) names a target: --target 20g (the stores' total) "
                    + "or --target-free 12g (the cache disk's free space); to evict whole units use --scope and --tool")
        }
        return req
    }

    private static func handlePrune(
        _ args: [String], client: HVFMachineClient, environment: [String: String], json: Bool
    ) async throws {
        let trim = try trimRequest(args)
        let req = try pruneRequest(args)
        let active = resolveClient(client, environment: environment)
        // A pass runs to its target within the janitor's time budget, then
        // answers: wait that long, and a little more.
        let budget =
            (try? HVFMachineConfig.load(from: client.layout.config))?.effectiveCachePolicy.effectiveEviction
            .effectivePassBudgetSeconds ?? HVFMachineCachePolicy.Eviction.defaultPassBudgetSeconds
        let res: HVFCachePruneResult
        if let trim {
            res = try await active.cacheTrim(trim, timeout: .seconds(budget + 30))
        } else {
            res = try await active.cachePrune(req, timeout: .seconds(budget + 30))
        }
        if json {
            try printJSON(res)
            return
        }
        pruneLines(res).forEach { print($0) }
    }

    /// `cache prune`'s text: what it freed (live trims of units in use
    /// apart), what stays and why, then one line per unit.
    static func pruneLines(_ res: HVFCachePruneResult) -> [String] {
        let verb = res.dryRun ? "WOULD FREE" : "FREED"
        let dirty = res.skippedDirty.map { ", \($0) skipped dirty" } ?? ""
        let protected = res.skippedProtected.map { ", \($0) skipped protected" } ?? ""
        var out = [
            "\(verb): \(formatBytes(res.freedBytes)) (\(res.evictedUnits) unit(s), \(res.freedFiles) file(s), "
                + "\(res.skippedInUse) skipped in-use\(dirty)\(protected))"
        ]
        if let live = res.liveTrimmedBytes, live > 0 {
            out.append(
                "LIVE TRIM: \(formatBytes(live)) (\(res.liveTrimmedFiles ?? 0) entries) from units in use, "
                    + "every one unused for the live-trim idle age")
        }
        out.append("BEFORE / AFTER: \(formatBytes(res.beforeBytes)) -> \(formatBytes(res.afterBytes))")
        if let short = res.shortBytes, short > 0 {
            var line = "SHORT:     \(formatBytes(short)) of the \(formatBytes(res.needBytes ?? 0)) the target needed"
            if let stopped = res.stoppedBy { line += " (stopped by its \(stopped))" }
            let pinned = (res.skipped ?? [:]).sorted { $0.value.bytes > $1.value.bytes }
            if !pinned.isEmpty {
                line += "; kept: " + pinned.map { "\($0.key) \(formatBytes($0.value.bytes))" }.joined(separator: ", ")
            }
            out.append(line)
        }
        for a in res.actions {
            let files = a.files.map { " (\($0) files)" } ?? ""
            let why = a.why.map { " — \($0)" } ?? a.reason.map { " — \($0)" } ?? ""
            out.append("  [\(padRight(a.action, 19))] \(a.scope)/\(a.unit): \(formatBytes(a.bytes))\(files)\(why)")
        }
        return out
    }

    /// `cache reclaim`'s request: `--system` adds the OS disk; `--budget`
    /// bounds it (the guest caps it at the policy's pass budget).
    static func reclaimRequest(_ args: [String]) throws -> HVFCacheReclaimRequest {
        let parsed = try parseArgs(
            args, boolFlags: ["--system"], valueFlags: ["--budget"], commandName: "cache reclaim")
        guard parsed.positionals.isEmpty else {
            throw UsageError(message: "cache reclaim takes no positional arguments")
        }
        return HVFCacheReclaimRequest(
            system: parsed.has("--system"),
            budgetSeconds: try parsed.value("--budget").map { try parseDurationSeconds($0, flag: "--budget") })
    }

    private static func handleReclaim(
        _ args: [String], client: HVFMachineClient, environment: [String: String], json: Bool
    ) async throws {
        let req = try reclaimRequest(args)
        let active = resolveClient(client, environment: environment)
        // The guest stops at its budget and answers; the client waits that
        // long, and a little more.
        let res = try await active.reclaimCacheDisks(system: req.system, budgetSeconds: req.budgetSeconds)
        if json {
            try printJSON(res)
            return
        }
        reclaimLines(res).forEach { print($0) }
    }

    /// `cache reclaim`'s text: one line per disk, then the total.
    static func reclaimLines(_ res: HVFCacheReclaimResult) -> [String] {
        res.disks.map(diskReclaimLine) + [
            "TOTAL: discarded \(formatBytes(res.discardedBytes)); the Mac frees up to that from the machine's disk "
                + "images"
        ]
    }

    /// One disk of a reclaim: what it discarded, in how many ranges and how
    /// long, and whether it got through the filesystem.
    static func diskReclaimLine(_ d: HVFCacheDiskReclaim) -> String {
        let name = d.disk == "system" ? "OS disk" : "\(d.disk) disk"
        let head = "\(name) (\(d.path)): "
        if d.unsupported == true { return head + "takes no discards" }
        var line =
            head + "discarded \(formatBytes(d.discardedBytes)) in \(d.ranges) range(s), "
            + String(format: "%.1f s", Double(d.durationMs) / 1000)
        if let error = d.error, !error.isEmpty {
            line += ", then failed: \(error)"
        } else if d.complete {
            line += ", complete"
        } else {
            line += ", stopped by its budget; the next reclaim resumes there"
        }
        return line
    }

    // MARK: Formatting & Parsing Helpers

    static func parseDurationSeconds(_ raw: String, flag: String = "--older-than") throws -> Int64 {
        let trimmed = raw.trimmingCharacters(in: .whitespaces).lowercased()
        let scale: Int64
        let numPart: Substring
        if trimmed.hasSuffix("d") {
            scale = 86400
            numPart = trimmed.dropLast()
        } else if trimmed.hasSuffix("h") {
            scale = 3600
            numPart = trimmed.dropLast()
        } else if trimmed.hasSuffix("m") {
            scale = 60
            numPart = trimmed.dropLast()
        } else if trimmed.hasSuffix("s") {
            scale = 1
            numPart = trimmed.dropLast()
        } else {
            scale = 1
            numPart = trimmed[...]
        }
        guard let value = Int64(numPart), value > 0 else {
            throw UsageError(message: "\(flag) wants a duration like 14d, 12h, 30m, or seconds, got '\(raw)'")
        }
        let (secs, overflow) = value.multipliedReportingOverflow(by: scale)
        guard !overflow else { throw UsageError(message: "\(flag) '\(raw)' is too large") }
        return secs
    }

    static func formatBytes(_ bytes: UInt64) -> String {
        let kb = 1024.0
        let mb = kb * 1024.0
        let gb = mb * 1024.0
        let v = Double(bytes)
        if v >= gb { return String(format: "%.2f GiB", v / gb) }
        if v >= mb { return String(format: "%.1f MiB", v / mb) }
        if v >= kb { return String(format: "%.1f KiB", v / kb) }
        return "\(bytes) B"
    }

    static func formatAge(_ secs: Int64) -> String {
        if secs < 0 { return "now" }
        if secs < 60 { return "\(secs)s ago" }
        if secs < 3600 { return "\(secs / 60)m ago" }
        if secs < 86400 { return "\(secs / 3600)h ago" }
        return "\(secs / 86400)d ago"
    }

    static func skipHint(_ reason: String) -> String {
        switch reason {
        case "user-env": return "container explicitly set the tool's cache env var"
        case "disabled-by-image": return "image environment disables this tool's cache"
        case "user-mount": return "user volume/bind mount overlaps the cache path"
        case "image-prewarmed": return "image already contains a prewarmed cache"
        case "not-installed": return "tool binary/home not found in image (use --cache +<tool> to force)"
        case "reserved-path": return "/micropod/cache overlaps a user mount or image directory"
        case "probe-failed": return "image probe failed; check `micropod telemetry issues`"
        case "not-selected": return "excluded by machine cache policy or --cache flag"
        case "busy-exclusive": return "another running container holds exclusive lock (e.g. yarn v1)"
        case "store-failed": return "store setup or lock failed; check guest logs"
        case "cache-disk-unavailable":
            return
                "the persistent cache disk (caches.ext4) is missing or did not mount this boot; "
                + "containers run uncached until it is repaired (`micropod cache status`)"
        case "policy-off": return "machine cache policy mode is off (`micropod cache policy --mode auto`)"
        case "label-off": return "disabled via io.micropod.cache=off label"
        case "env-off": return "disabled via MICROPOD_CACHE=off"
        case "image-off": return "disabled by image MICROPOD_CACHE=off"
        case "rootless": return "private rootless containers do not attach shared caches"
        case "no-scope": return "no default scope set; pass --cache-scope <name> or set --default-scope"
        case "no-store-to-read":
            return "an untrusted or read-only container only reads, and no trusted container has filled this store yet"
        case "scope-not-allowed": return "the policy's default scope is not in its allowed scopes"
        case "shared-store-retired":
            return
                "an older engine shared this tool's store across projects in scope global; recreate the "
                + "container to use its own scope's store"
        default: return reason
        }
    }

    private static func padRight(_ s: String, _ width: Int) -> String {
        s.count >= width ? s : s + String(repeating: " ", count: width - s.count)
    }

    private static func padLeft(_ s: String, _ width: Int) -> String {
        s.count >= width ? s : String(repeating: " ", count: width - s.count) + s
    }

    private static func printJSON(_ value: some Encodable) throws {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]
        print(String(decoding: try encoder.encode(value), as: UTF8.self))
    }
}
