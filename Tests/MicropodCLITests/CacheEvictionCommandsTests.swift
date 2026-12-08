import MicropodCore
import MicropodRuntime
import XCTest

@testable import MicropodCLI

/// The eviction surface of the CLI: `cache policy`'s eviction flags, `cache
/// prune`'s targets and live trim, `cache status`'s pressure and janitor
/// lines, and `cache explain <scope>/<unit>`.
final class CacheEvictionCommandsTests: XCTestCase {
    private func policy(_ args: [String], from original: HVFMachineCachePolicy = HVFMachineCachePolicy()) throws
        -> HVFMachineCachePolicy
    {
        let parsed = try parseArgs(
            args, boolFlags: [], valueFlags: MachineCommands.policyValueFlags, commandName: "machine cache policy")
        return try MachineCommands.applyPolicyFlags(parsed, to: original)
    }

    func testEvictionFlagsEditThePolicyAndDefaultRestores() throws {
        let p = try policy([
            "--max-bytes", "28g", "--min-free-bytes", "6g", "--unit-cap", "40%", "--low-water", "85%",
            "--target-free", "12g", "--live-trim", "on", "--live-trim-idle", "8h", "--janitor-interval", "10m",
            "--janitor-budget", "90s", "--protect-scopes", "main,release-*", "--scope-cap", "ci=10g",
            "--scope-priority", "ci=-5,main=10", "--tool-cap", "gobuild=20g", "--tool-live-trim", "gobuild=off",
        ])
        let e = try XCTUnwrap(p.eviction)
        XCTAssertEqual(e.unitCapPct, 40)
        XCTAssertNil(e.unitCapBytes)
        XCTAssertEqual(e.lowWaterPct, 85)
        XCTAssertEqual(e.targetFreeBytes, 12 << 30)
        XCTAssertEqual(e.liveTrim, true)
        XCTAssertEqual(e.liveTrimIdleSeconds, 8 * 3600)
        XCTAssertEqual(e.intervalSeconds, 600)
        XCTAssertEqual(e.passBudgetSeconds, 90)
        XCTAssertEqual(e.protectedScopes, ["main", "release-*"])
        XCTAssertEqual(e.scopes?["ci"]?.capBytes, 10 << 30)
        XCTAssertEqual(e.scopes?["ci"]?.priority, -5)
        XCTAssertEqual(e.scopes?["main"]?.priority, 10)
        XCTAssertEqual(e.tools?["gobuild"]?.capBytes, 20 << 30)
        XCTAssertEqual(e.tools?["gobuild"]?.liveTrim, false)

        // A size cap replaces the share; off is no cap; default drops both.
        XCTAssertEqual(try policy(["--unit-cap", "20g"], from: p).eviction?.unitCapBytes, 20 << 30)
        XCTAssertNil(try policy(["--unit-cap", "20g"], from: p).eviction?.unitCapPct)
        XCTAssertEqual(try policy(["--unit-cap", "off"], from: p).eviction?.unitCapPct, 0)
        let reset = try policy(
            [
                "--unit-cap", "default", "--low-water", "default", "--target-free", "auto", "--live-trim", "default",
                "--live-trim-idle", "default", "--janitor-interval", "default", "--janitor-budget", "default",
                "--protect-scopes", "none", "--scope-cap", "ci=off", "--scope-priority", "ci=default,main=default",
                "--tool-cap", "gobuild=default", "--tool-live-trim", "gobuild=default",
            ], from: p)
        XCTAssertNil(reset.eviction, "every knob back at its default leaves no eviction in machine.json")
        XCTAssertEqual(reset.maxBytes, 28 << 30, "the ceiling is not an eviction flag")
        // Other flags leave eviction alone.
        XCTAssertEqual(try policy(["--share-l0", "on"], from: p).eviction, p.eviction)
    }

    func testEvictionFlagErrorsSayWhatIsWrongAndTheFix() {
        for (bad, message) in [
            (["--unit-cap", "3%"], "--unit-cap 50%"),
            (["--unit-cap", "lots"], "--unit-cap wants a size"),
            (["--low-water", "120%"], "lowWaterPct 120 is outside 50...99"),
            (["--live-trim-idle", "30m"], "under 6h could take an entry a running build still opens"),
            (["--live-trim", "maybe"], "--live-trim wants on, off or default"),
            (["--janitor-interval", "soon"], "--janitor-interval wants a duration"),
            (["--min-free-bytes", "8g", "--target-free", "6g"], "not above the free-space floor 8 GiB"),
            (["--scope-cap", "ci"], "--scope-cap wants NAME=VALUE"),
            (["--scope-priority", "ci=high"], "--scope-priority wants SCOPE=N"),
            (["--scope-priority", "ci=1000"], "scopes.ci.priority 1000"),
            (["--tool-live-trim", "npm=on"], "npm cannot be trimmed while a container uses it"),
            (["--protect-scopes", "Bad"], "protectedScopes entry 'Bad'"),
        ] {
            XCTAssertThrowsError(try policy(bad), "\(bad)") { error in
                XCTAssertTrue(error is UsageError, "\(bad): \(error)")
                XCTAssertTrue("\(error)".contains(message), "\(message): \(error)")
                XCTAssertFalse("\(error)".contains("invalidArgument"), "\(error)")
            }
        }
    }

    func testPolicyShowListsEveryKnobAndItsSource() throws {
        var p = HVFMachineCachePolicy(maxBytes: 28 << 30)
        p.eviction = .init(liveTrimIdleSeconds: 8 * 3600)
        let lines = MachineCommands.evictionLines(p)
        XCTAssertTrue(lines[0].hasPrefix("eviction:"), "\(lines)")
        let idle = try XCTUnwrap(lines.first { $0.contains("eviction.liveTrimIdleSeconds") })
        XCTAssertTrue(idle.contains("8h") && idle.contains("[machine.json]") && idle.contains("--live-trim-idle"), idle)
        let cap = try XCTUnwrap(lines.first { $0.contains("eviction.unitCapPct") })
        XCTAssertTrue(cap.contains("50% of the budget") && cap.contains("[default]"), cap)
        let ceiling = try XCTUnwrap(lines.first { $0.contains("maxBytes ") })
        XCTAssertTrue(ceiling.contains("28 GiB") && ceiling.contains("[machine.json]"), ceiling)
    }

    /// The flags that narrow a pass make a trim, on a route of its own that
    /// an older engine refuses; without them the command is the prune every
    /// engine reads alike. A request can only turn live trim off.
    func testTrimFlagsMakeATrimAndTheRestAPrune() throws {
        let t = try XCTUnwrap(
            CacheCommands.trimRequest([
                "--target", "28g", "--target-free", "12g", "--no-live", "--unit", "ci/gobuild", "--dry-run",
            ]))
        XCTAssertEqual(t.maxBytes, 28 << 30)
        XCTAssertEqual(t.targetFreeBytes, 12 << 30)
        XCTAssertEqual(t.live, false)
        XCTAssertEqual(t.scope, "ci")
        XCTAssertEqual(t.unit, "gobuild")
        XCTAssertTrue(t.dryRun)
        XCTAssertEqual(t.body["live"] as? Bool, false)
        let plain = try XCTUnwrap(CacheCommands.trimRequest(["--unit", "gobuild", "--target-free", "1g"]))
        XCTAssertNil(plain.scope)
        XCTAssertNil(plain.live)
        XCTAssertNil(plain.body["live"], "nothing turns live trim on from a request")
        XCTAssertNil(try CacheCommands.trimRequest(["--target", "20g", "--scope", "a"]), "a prune")
        XCTAssertEqual(try CacheCommands.pruneRequest(["--target", "20g"]).maxBytes, 20 << 30)
        for (bad, message) in [
            (["--live"], "unknown flag"),
            (["--unit", "gobuild"], "names a target"),
            (["--target", "1g", "--max-bytes", "2g"], "same target"),
            (["--scope", "a", "--unit", "b/gobuild", "--target-free", "1g"], "names scope b"),
            (["--target-free", "lots"], "--target-free wants a size"),
            (["--target-free", "1g", "--older-than", "14d"], "--older-than is a prune's"),
        ] {
            XCTAssertThrowsError(try CacheCommands.trimRequest(bad), "\(bad)") { error in
                XCTAssertTrue(error is UsageError, "\(bad): \(error)")
                XCTAssertTrue("\(error)".contains(message), "\(message): \(error)")
            }
        }
        XCTAssertNil(CacheCommands.unitReference("my-container"))
        XCTAssertNil(CacheCommands.unitReference("a/b/c"))
        XCTAssertEqual(CacheCommands.unitReference("proj/pip.u1000")?.1, "pip.u1000")
    }

    func testPruneLinesShowLiveTrimsAndWhatStayed() throws {
        let body = #"""
            {"dryRun":true,"reason":"cli-prune","freedBytes":53687091200,"freedFiles":51000,"evictedUnits":0,
             "skippedInUse":1,"beforeBytes":98568000000,"afterBytes":44880908800,
             "liveTrimmedBytes":53687091200,"liveTrimmedFiles":51000,"needBytes":60000000000,"shortBytes":6312908800,
             "skipped":{"in-use":{"units":1,"files":0,"bytes":2621440}},
             "actions":[{"scope":"ci","unit":"gobuild","action":"would-live-trim","files":51000,"bytes":53687091200,"reason":"prune"},
                        {"scope":"ci","unit":"gomod","action":"skipped-in-use","bytes":2621440,"pin":"in-use",
                         "why":"in use; Go's module cache is source a running build reads in place"}]}
            """#
        let res = try JSONDecoder().decode(HVFCachePruneResult.self, from: Data(body.utf8))
        let text = CacheCommands.pruneLines(res).joined(separator: "\n")
        XCTAssertTrue(text.contains("WOULD FREE: 50.00 GiB"), text)
        XCTAssertTrue(text.contains("LIVE TRIM: 50.00 GiB (51000 entries) from units in use"), text)
        XCTAssertTrue(text.contains("SHORT:"), text)
        XCTAssertTrue(text.contains("kept: in-use 2.5 MiB"), text)
        XCTAssertTrue(text.contains("[would-live-trim    ] ci/gobuild"), text)
        XCTAssertTrue(text.contains("ci/gomod: 2.5 MiB — in use; Go's module cache"), text)
    }

    func testStatusPressureJanitorAndOverCapLines() throws {
        let pressure = #"""
            {"state":"critical","reason":"1.2 GiB free, under the 6.0 GiB floor","totalBytes":101361000000,
             "freeBytes":1288490188,"criticalFreeBytes":6442450944,"warnFreeBytes":12884901888,"storesBytes":98568000000,
             "reclaimableBytes":60000000000,"pinnedBytes":38568000000,"pinnedByReason":{"in-use-recent":8589934592},
             "pinned":[{"scope":"ci","unit":"gobuild","bytes":8589934592,"reason":"in-use-recent","why":"used within 6h"}],
             "stuck":false,"measuredUnix":1796000000}
            """#
        let p = try JSONDecoder().decode(HVFCachePressure.self, from: Data(pressure.utf8))
        let lines = CacheCommands.pressureLines(p)
        XCTAssertTrue(lines[0].hasPrefix("critical — 1.20 GiB free"), lines[0])
        XCTAssertTrue(lines[0].contains("under the 6.0 GiB floor"), lines[0])
        XCTAssertTrue(lines[1].contains("pinned") && lines[1].contains("in-use-recent 8.00 GiB"), lines[1])
        XCTAssertTrue(lines[2].contains("ci/gobuild 8.00 GiB in-use-recent: used within 6h"), lines[2])

        let janitor = #"""
            {"intervalSeconds":300,"passBudgetSeconds":120,"nextRunUnix":1796000240,"running":false,
             "last":{"unix":1796000000,"trigger":"pressure","durationMs":4200,"freedBytes":53687091200,"freedFiles":51000,
                     "liveTrimmedBytes":53687091200,"units":0,"freeAfterBytes":60000000000,"stoppedBy":"time-budget"}}
            """#
        let j = try JSONDecoder().decode(HVFCacheJanitorState.self, from: Data(janitor.utf8))
        let line = CacheCommands.janitorLine(j, now: 1_796_000_060)
        XCTAssertTrue(line.hasPrefix("every 5m, each pass at most 2m"), line)
        XCTAssertTrue(line.contains("last pressure pass 1m ago: freed 50.00 GiB (50.00 GiB live-trimmed)"), line)
        XCTAssertTrue(line.contains("stopped by its time-budget"), line)
        XCTAssertTrue(line.hasSuffix("next in 3m"), line)
        XCTAssertFalse(line.contains("reclaim"), "no reclaim yet: \(line)")
        var reclaimed = j
        reclaimed.lastReclaim = try JSONDecoder().decode(
            HVFCacheReclaimRecord.self,
            from: Data(
                #"{"unix":1795999940,"trigger":"janitor","discardedBytes":12884901888,"disks":[{"disk":"cache","path":"/var/lib/micropod/caches","discardedBytes":12884901888,"ranges":95,"durationMs":3400,"complete":true}]}"#
                    .utf8))
        let withReclaim = CacheCommands.janitorLine(reclaimed, now: 1_796_000_060)
        XCTAssertTrue(
            withReclaim.contains("; last reclaim (janitor) 2m ago: discarded 12.00 GiB for the Mac to free"),
            withReclaim)
        XCTAssertTrue(withReclaim.hasSuffix("next in 3m"), withReclaim)

        let units = #"""
            [{"scope":"ci","kind":"gobuild","unit":"gobuild","layer":"L1","path":"scopes/ci/gobuild","bytes":69363000000,
              "logicalBytes":0,"files":1,"lastUsedUnix":0,"inUse":true,"capBytes":15032385536,"overCapBytes":54330614464,
              "liveTrim":true},
             {"scope":"a","kind":"npm","unit":"npm","layer":"L0","path":"scopes/a/npm","bytes":1,"logicalBytes":1,
              "files":1,"lastUsedUnix":0,"inUse":false,"protected":true}]
            """#
        let decoded = try JSONDecoder().decode([HVFCacheUnitUsage].self, from: Data(units.utf8))
        let over = CacheCommands.overCapLines(decoded)
        XCTAssertEqual(over.count, 1)
        XCTAssertTrue(
            over[0].contains("ci/gobuild holds 64.60 GiB") && over[0].contains("(in use: live trim on, where"),
            over[0])
        var pinned = decoded[0]
        pinned.liveTrim = false
        let pinnedLine = CacheCommands.overCapLines([pinned])[0]
        XCTAssertTrue(
            pinnedLine.contains("pinned until its containers release it") && pinnedLine.contains("recycled"), pinnedLine
        )
        XCTAssertFalse(pinnedLine.contains("--live-trim on"), "live trim is experimental: never the advice")
        XCTAssertTrue(CacheCommands.liveTrimLine("off").hasPrefix("off (experimental"))
        XCTAssertTrue(CacheCommands.liveTrimLine("on").contains("copy-on-write views"))
        XCTAssertTrue(
            CacheCommands.unitState(decoded[0]).hasPrefix("in-use,over-cap(+"), CacheCommands.unitState(decoded[0]))
        XCTAssertEqual(CacheCommands.unitState(decoded[1]), "idle,protected")
    }

    func testUnitExplainLines() throws {
        let body = #"""
            {"usage":{"scope":"ci","kind":"gobuild","unit":"gobuild","layer":"L1","path":"scopes/ci/gobuild",
                      "bytes":69363000000,"logicalBytes":0,"files":1,"lastUsedUnix":0,"inUse":true,"coldBytes":60000000000,
                      "capBytes":15032385536,"overCapBytes":54330614464,"liveTrim":true},
             "evictable":"live-trim","summary":"in use; a pass can take the 55.9 GiB of it nobody used for 6h",
             "reasons":["a container holds it, so no pass evicts it whole"],
             "liveTrim":{"kind":true,"kindWhy":"Go's build cache reads a missing entry as a miss","policy":true,
                         "idleSeconds":21600,"gate":{"ok":true,"holders":3,"direct":1,"views":2}},
             "capFrom":"default (half the budget)","priority":0}
            """#
        let info = try JSONDecoder().decode(HVFCacheUnitExplain.self, from: Data(body.utf8))
        let text = CacheCommands.unitExplainLines(info).joined(separator: "\n")
        XCTAssertTrue(text.contains("EVICTABLE: live-trim — in use; a pass can take"), text)
        XCTAssertTrue(text.contains("LIVE TRIM: the kind allows it"), text)
        XCTAssertTrue(text.contains("on, for entries unused for 6h"), text)
        XCTAssertTrue(
            text.contains("HOLDERS:   3 (1 bound to the store, 2 copy-on-write view(s)); a live trim may run"), text)
        XCTAssertTrue(text.contains("CAP:       14.00 GiB (default (half the budget)), 50.60 GiB over"), text)
        XCTAssertTrue(text.contains("  - a container holds it"), text)
        XCTAssertFalse(text.contains("UPPERS:"), "no view uppers reported: \(text)")
        let upperInfo = try JSONDecoder().decode(
            HVFCacheUnitExplain.self,
            from: Data(
                body.replacingOccurrences(of: #""coldBytes":60000000000,"#, with: #""viewUpperBytes":3221225472,"#)
                    .utf8))
        XCTAssertEqual(upperInfo.usage.viewUpperBytes, 3 << 30)
        XCTAssertTrue(
            CacheCommands.unitExplainLines(upperInfo).contains {
                $0.hasPrefix("UPPERS:    3.00 GiB in its views' uppers") && $0.contains("no pass frees them")
            })
    }

    /// `cache reclaim`: --system adds the OS disk, --budget bounds it, and
    /// the body names only what was given.
    func testReclaimFlags() throws {
        let plain = try CacheCommands.reclaimRequest([])
        XCTAssertFalse(plain.system)
        XCTAssertNil(plain.budgetSeconds)
        XCTAssertTrue(plain.body.isEmpty, "the cache disk, within the policy's pass budget: \(plain.body)")
        let both = try CacheCommands.reclaimRequest(["--system", "--budget", "90s"])
        XCTAssertTrue(both.system)
        XCTAssertEqual(both.budgetSeconds, 90)
        XCTAssertEqual(both.body["system"] as? Bool, true)
        XCTAssertEqual(both.body["budgetSeconds"] as? Int64, 90)
        XCTAssertEqual(try CacheCommands.reclaimRequest(["--budget=2m"]).budgetSeconds, 120)
        for (bad, message) in [
            (["--budget", "soon"], "--budget wants a duration"),
            (["--budget", "0"], "--budget wants a duration"),
            (["--all"], "unknown flag"),
            (["cache"], "takes no positional arguments"),
        ] {
            XCTAssertThrowsError(try CacheCommands.reclaimRequest(bad), "\(bad)") { error in
                XCTAssertTrue(error is UsageError, "\(bad): \(error)")
                XCTAssertTrue("\(error)".contains(message), "\(message): \(error)")
            }
        }
    }

    /// `cache reclaim`'s text: one line per disk (finished, stopped by its
    /// budget, failed, or taking no discards), then the total.
    func testReclaimLinesSayWhatEachDiskGaveBack() throws {
        let body = #"""
            {"discardedBytes":14495514624,"disks":[
             {"disk":"cache","path":"/var/lib/micropod/caches","discardedBytes":13207024435,"ranges":95,"durationMs":3400,
              "complete":true},
             {"disk":"system","path":"/var/lib/micropod/engine","discardedBytes":1288490189,"ranges":4,"durationMs":120000,
              "complete":false}]}
            """#
        let res = try JSONDecoder().decode(HVFCacheReclaimResult.self, from: Data(body.utf8))
        let lines = CacheCommands.reclaimLines(res)
        XCTAssertEqual(lines.count, 3)
        XCTAssertEqual(
            lines[0], "cache disk (/var/lib/micropod/caches): discarded 12.30 GiB in 95 range(s), 3.4 s, complete")
        XCTAssertEqual(
            lines[1],
            "OS disk (/var/lib/micropod/engine): discarded 1.20 GiB in 4 range(s), 120.0 s, stopped by its budget; "
                + "the next reclaim resumes there")
        XCTAssertTrue(lines[2].hasPrefix("TOTAL: discarded 13.50 GiB"), lines[2])

        let failed = try JSONDecoder().decode(
            HVFCacheDiskReclaim.self,
            from: Data(
                #"{"disk":"cache","path":"/var/lib/micropod/caches","discardedBytes":1073741824,"ranges":1,"durationMs":400,"complete":false,"error":"input/output error"}"#
                    .utf8))
        XCTAssertEqual(
            CacheCommands.diskReclaimLine(failed),
            "cache disk (/var/lib/micropod/caches): discarded 1.00 GiB in 1 range(s), 0.4 s, then failed: "
                + "input/output error")
        let unsupported = try JSONDecoder().decode(
            HVFCacheDiskReclaim.self,
            from: Data(
                #"{"disk":"system","path":"/var/lib/micropod/engine","discardedBytes":0,"ranges":0,"durationMs":1,"complete":false,"error":"the filesystem takes no discards (operation not supported)","unsupported":true}"#
                    .utf8))
        XCTAssertEqual(
            CacheCommands.diskReclaimLine(unsupported), "OS disk (/var/lib/micropod/engine): takes no discards")
    }
}
