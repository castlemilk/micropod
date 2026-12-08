import Foundation
import XCTest

@testable import MicropodCore
@testable import MicropodRuntime

/// `cache.eviction`: the host validates it as the guest does (guest/runner
/// caches_eviction_policy_linux.go), keeps it in machine.json and renders it
/// into cache-policy.json; every knob reports whether it is the default.
final class HVFMachineCacheEvictionTests: XCTestCase {
    func testEvictionRoundTripsAndRenders() throws {
        let json = #"""
            {"version":1,"maxBytes":30064771072,"minFreeBytes":6442450944,
             "eviction":{"unitCapPct":40,"liveTrimIdleSeconds":28800,"protectedScopes":["release-*"],
                         "scopes":{"main":{"priority":10,"capBytes":10737418240}},
                         "tools":{"gobuild":{"capBytes":21474836480}},"later":1}}
            """#
        let policy = try JSONDecoder().decode(HVFMachineCachePolicy.self, from: Data(json.utf8))
        let e = try XCTUnwrap(policy.eviction)
        XCTAssertEqual(e.unitCapPct, 40)
        XCTAssertEqual(e.liveTrimIdleSeconds, 28800)
        XCTAssertEqual(e.protectedScopes, ["release-*"])
        XCTAssertEqual(e.scopes?["main"], .init(capBytes: 10 << 30, priority: 10))
        XCTAssertEqual(e.tools?["gobuild"]?.capBytes, 20 << 30)
        XCTAssertEqual(e.extra["later"], .number(1))
        XCTAssertNil(policy.extra["eviction"])
        XCTAssertNoThrow(try policy.validate())
        let rendered = try JSONSerialization.jsonObject(with: try policy.render()) as? [String: Any]
        let ev = rendered?["eviction"] as? [String: Any]
        XCTAssertEqual(ev?["unitCapPct"] as? Int, 40)
        XCTAssertEqual(ev?["liveTrimIdleSeconds"] as? Int, 28800)
        XCTAssertEqual((ev?["scopes"] as? [String: Any])?.keys.sorted(), ["main"])
        XCTAssertEqual(ev?["later"] as? Int, 1, "unknown keys pass through to the guest")
        // Absent or empty, nothing is rendered: the guest's digest of a
        // default policy is unchanged.
        let plain = try JSONSerialization.jsonObject(with: try HVFMachineCachePolicy().render()) as? [String: Any]
        XCTAssertNil(plain?["eviction"])
        let empty = try JSONDecoder().decode(
            HVFMachineCachePolicy.self, from: Data(#"{"version":1,"eviction":{}}"#.utf8))
        XCTAssertNil(empty.eviction)
    }

    func testEvictionValidationSaysWhatIsWrongAndHowToFixIt() {
        let cases: [(HVFMachineCachePolicy.Eviction, UInt64?, UInt64?, String, String)] = [
            (.init(unitCapPct: 3), nil, nil, "unitCapPct 3 is outside 5...100", "--unit-cap 50%"),
            (.init(unitCapBytes: 1 << 20), nil, nil, "below 64 MiB", "--unit-cap 20g"),
            (.init(unitCapBytes: 40 << 30), 28 << 30, nil, "above maxBytes 28 GiB", "--unit-cap 50%"),
            (.init(lowWaterPct: 100), nil, nil, "lowWaterPct 100 is outside 50...99", "--low-water 90%"),
            (
                .init(targetFreeBytes: 4 << 30), nil, 6 << 30, "not above the free-space floor 6 GiB",
                "--target-free auto"
            ),
            (.init(targetFreeBytes: 1 << 30), nil, nil, "not above the free-space floor 2 GiB", "--target-free auto"),
            (.init(liveTrimIdleSeconds: 7200), nil, nil, "under 6h could take an entry", "--live-trim-idle 24h"),
            (.init(capIdleSeconds: 60), nil, nil, "capIdleSeconds 60 is outside 1h...30d", "--cap-idle 6h"),
            (.init(intervalSeconds: 5), nil, nil, "intervalSeconds 5", "--janitor-interval 5m"),
            (.init(passBudgetSeconds: 7200), nil, nil, "passBudgetSeconds 7200", "--janitor-budget 2m"),
            (.init(protectedScopes: ["Main"]), nil, nil, "protectedScopes entry 'Main'", "--protect-scopes"),
            (.init(scopes: ["a": .init(priority: 500)]), nil, nil, "scopes.a.priority 500", "--scope-priority a=0"),
            (.init(tools: ["bogus": .init()]), nil, nil, "tools key 'bogus'", "--tool-cap"),
            (.init(tools: ["npm": .init(liveTrim: true)]), nil, nil, "npm cannot be trimmed", "--tool-live-trim npm"),
        ]
        for (eviction, maxBytes, minFree, message, fix) in cases {
            XCTAssertThrowsError(try eviction.validate(maxBytes: maxBytes, minFreeBytes: minFree), message) { error in
                let text = error.localizedDescription
                XCTAssertTrue(text.contains(message), "\(message): \(text)")
                XCTAssertTrue(text.contains("`micropod cache policy \(fix)"), "\(fix): \(text)")
            }
        }
        XCTAssertNoThrow(
            try HVFMachineCachePolicy.Eviction(
                unitCapPct: 0, lowWaterPct: 80, targetFreeBytes: 12 << 30, liveTrim: false,
                liveTrimIdleSeconds: 21600, capIdleSeconds: 3600, intervalSeconds: 60, passBudgetSeconds: 30,
                protectedScopes: ["ci-*"],
                tools: ["gobuild": .init(capBytes: 1 << 30, liveTrim: true)]
            ).validate(maxBytes: 28 << 30, minFreeBytes: 6 << 30))
        // The policy validates its eviction with the ceiling and floor it has.
        var policy = HVFMachineCachePolicy(minFreeBytes: 8 << 30)
        policy.eviction = .init(targetFreeBytes: 8 << 30)
        XCTAssertThrowsError(try policy.validate())
    }

    func testEvictionSettingsSayDefaultOrSet() {
        let defaults = HVFMachineCachePolicy().evictionSettings
        XCTAssertTrue(defaults.allSatisfy { $0.source == "default" }, "\(defaults)")
        let byKey = Dictionary(uniqueKeysWithValues: defaults.map { ($0.key, $0) })
        XCTAssertEqual(byKey["eviction.unitCapPct / unitCapBytes"]?.value, "50% of the budget")
        XCTAssertEqual(byKey["eviction.liveTrim"]?.value, "off", "live trim is opt-in in this release")
        XCTAssertEqual(byKey["eviction.liveTrimIdleSeconds"]?.value, "24h")
        XCTAssertEqual(byKey["eviction.capIdleSeconds"]?.value, "6h")
        XCTAssertEqual(byKey["eviction.intervalSeconds"]?.value, "5m")
        XCTAssertEqual(byKey["eviction.passBudgetSeconds"]?.value, "2m")
        XCTAssertEqual(byKey["maxBytes"]?.value, "none")

        var policy = HVFMachineCachePolicy(maxBytes: 28 << 30)
        policy.eviction = .init(unitCapBytes: 10 << 30, liveTrim: false, scopes: ["main": .init(priority: 5)])
        let set = Dictionary(uniqueKeysWithValues: policy.evictionSettings.map { ($0.key, $0) })
        XCTAssertEqual(set["maxBytes"]?.value, "28 GiB")
        XCTAssertEqual(set["maxBytes"]?.source, "machine.json")
        XCTAssertEqual(set["eviction.unitCapPct / unitCapBytes"]?.value, "10 GiB")
        XCTAssertEqual(set["eviction.liveTrim"]?.value, "off")
        XCTAssertEqual(set["eviction.liveTrim"]?.source, "machine.json")
        XCTAssertEqual(set["eviction.scopes.main.priority"]?.value, "5")
        XCTAssertEqual(set["eviction.lowWaterPct"]?.source, "default")
    }

    /// The guest's pressure and janitor reports decode, and an older guest's
    /// inventory (without them) still does.
    func testPressureAndJanitorDecode() throws {
        let body = #"""
            {"state":"critical","reason":"1.2 GiB free, under the 6.0 GiB floor","totalBytes":101361000000,
             "freeBytes":1288490188,"criticalFreeBytes":6442450944,"warnFreeBytes":12884901888,
             "storesBytes":98568000000,"ceilingBytes":30064771072,"reclaimableBytes":60000000000,
             "pinnedBytes":38568000000,"pinnedByReason":{"in-use-recent":8000000000},
             "pinned":[{"scope":"ci","unit":"gobuild","bytes":8000000000,"reason":"in-use-recent"},
                       {"scope":"ci","unit":"gomod","bytes":1,"reason":"in-use","why":"w",
                        "holders":{"total":2,"containers":1,"views":0,"direct":1,"readOnly":0,"foreign":1},
                        "containers":[{"id":"0123456789ab","name":"runner","createdUnix":1795000000,"owner":"ci"}],
                        "moreContainers":3,"laterKey":true}],
             "needBytes":71510000000,"stuck":true,"measuredUnix":1796000000}
            """#
        let p = try JSONDecoder().decode(HVFCachePressure.self, from: Data(body.utf8))
        XCTAssertEqual(p.state, "critical")
        XCTAssertTrue(p.stuck)
        XCTAssertEqual(p.pinned?.first?.reason, "in-use-recent")
        XCTAssertNil(p.pinned?.first?.holders, "a guest before pinned-holders sends none")
        let held = try XCTUnwrap(p.pinned?.last)
        XCTAssertEqual(
            held.holders, .init(total: 2, containers: 1, views: 0, direct: 1, readOnly: 0, foreign: 1))
        XCTAssertEqual(
            held.containers?.first, .init(id: "0123456789ab", name: "runner", createdUnix: 1_795_000_000, owner: "ci"))
        XCTAssertEqual(held.moreContainers, 3)
        let janitor = #"""
            {"intervalSeconds":300,"passBudgetSeconds":120,"nextRunUnix":1796000300,"running":false,
             "last":{"unix":1796000000,"trigger":"pressure","durationMs":4200,"targetFreeBytes":12884901888,
                     "freedBytes":53687091200,"freedFiles":51000,"liveTrimmedBytes":53687091200,"units":0,
                     "skipped":{"in-use":{"units":1,"files":0,"bytes":1}},"freeAfterBytes":60000000000}}
            """#
        let j = try JSONDecoder().decode(HVFCacheJanitorState.self, from: Data(janitor.utf8))
        XCTAssertEqual(j.last?.liveTrimmedBytes, 50 << 30)
        XCTAssertEqual(j.last?.skipped?["in-use"]?.units, 1)
        XCTAssertNil(j.last?.reclaimedBytes)
        XCTAssertNil(j.lastReclaim, "a guest before reclaims")
    }

    /// A reclaim's answer, the janitor's last reclaim, a pass's reclaimed
    /// bytes and a unit's view uppers decode; a reclaim's body names only
    /// what was asked; the wait is the budget (no more than the policy's
    /// pass budget) and 30 s.
    func testReclaimDecodesAndWaitsItsBudget() throws {
        let janitor = #"""
            {"intervalSeconds":300,"passBudgetSeconds":120,"running":false,
             "last":{"unix":1796000000,"trigger":"timer","durationMs":4200,"freedBytes":2147483648,"freedFiles":10,
                     "units":1,"freeAfterBytes":60000000000,"reclaimedBytes":1073741824},
             "lastReclaim":{"unix":1796000010,"trigger":"janitor","discardedBytes":1073741824,
                            "disks":[{"disk":"cache","path":"/var/lib/micropod/caches","discardedBytes":1073741824,
                                      "ranges":3,"durationMs":30000,"complete":false}]}}
            """#
        let j = try JSONDecoder().decode(HVFCacheJanitorState.self, from: Data(janitor.utf8))
        XCTAssertEqual(j.last?.reclaimedBytes, 1 << 30)
        XCTAssertEqual(j.lastReclaim?.trigger, "janitor")
        XCTAssertEqual(j.lastReclaim?.disks?.first?.ranges, 3)
        XCTAssertEqual(j.lastReclaim?.disks?.first?.complete, false)
        let answer = #"""
            {"discardedBytes":0,"disks":[{"disk":"system","path":"/var/lib/micropod/engine","discardedBytes":0,
              "ranges":0,"durationMs":1,"complete":false,"error":"the filesystem takes no discards","unsupported":true}]}
            """#
        let res = try JSONDecoder().decode(HVFCacheReclaimResult.self, from: Data(answer.utf8))
        XCTAssertEqual(res.disks.first?.unsupported, true)
        XCTAssertEqual(res.disks.first?.error, "the filesystem takes no discards")
        let unit = try JSONDecoder().decode(
            HVFCacheUnitUsage.self,
            from: Data(
                #"{"scope":"ci","kind":"gobuild","unit":"gobuild","layer":"L1","path":"p","bytes":1,"logicalBytes":1,"files":1,"lastUsedUnix":0,"inUse":true,"viewUpperBytes":4096}"#
                    .utf8))
        XCTAssertEqual(unit.viewUpperBytes, 4096)

        XCTAssertTrue(HVFCacheReclaimRequest().body.isEmpty)
        let body = HVFCacheReclaimRequest(system: true, budgetSeconds: 30).body
        XCTAssertEqual(body["system"] as? Bool, true)
        XCTAssertEqual(body["budgetSeconds"] as? Int64, 30)
        XCTAssertEqual(hvfCacheReclaimFeature, "cache-reclaim")

        let root = URL(fileURLWithPath: "/tmp/mp-reclaim-\(UUID().uuidString.prefix(8))")
        defer { try? FileManager.default.removeItem(at: root) }
        let layout = HVFMachineLayout(root: root)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        let client = HVFMachineClient(layout: layout, environment: [:])
        XCTAssertEqual(client.cacheReclaimWait(budgetSeconds: nil), .seconds(150), "the default pass budget")
        XCTAssertEqual(client.cacheReclaimWait(budgetSeconds: 30), .seconds(60))
        XCTAssertEqual(client.cacheReclaimWait(budgetSeconds: 3600), .seconds(150), "the guest stops at the policy's")
        var policy = HVFMachineCachePolicy()
        policy.eviction = .init(passBudgetSeconds: 600)
        var config = HVFMachineConfig()
        config.cache = policy
        try config.save(to: layout.config)
        XCTAssertEqual(client.cacheReclaimWait(budgetSeconds: nil), .seconds(630))
        XCTAssertEqual(client.cacheReclaimWait(budgetSeconds: 3600), .seconds(630))
    }

    /// The floor a target must clear follows the cache disk's size, as the
    /// guest's does.
    func testTheTargetFreeFloorFollowsTheCacheDisk() {
        XCTAssertEqual(HVFMachineCachePolicy.Eviction.floor(minFreeBytes: nil, cacheDiskBytes: nil), 2 << 30)
        XCTAssertEqual(HVFMachineCachePolicy.Eviction.floor(minFreeBytes: nil, cacheDiskBytes: 100 << 30), 5 << 30)
        XCTAssertEqual(HVFMachineCachePolicy.Eviction.floor(minFreeBytes: 6 << 30, cacheDiskBytes: 100 << 30), 6 << 30)
        XCTAssertThrowsError(
            try HVFMachineCachePolicy.Eviction(targetFreeBytes: 4 << 30)
                .validate(maxBytes: nil, minFreeBytes: nil, cacheDiskBytes: 100 << 30))
        XCTAssertNoThrow(
            try HVFMachineCachePolicy.Eviction(targetFreeBytes: 12 << 30)
                .validate(maxBytes: nil, minFreeBytes: nil, cacheDiskBytes: 100 << 30))
        XCTAssertFalse(HVFMachineCachePolicy.Eviction().effectiveLiveTrim)
    }
}
