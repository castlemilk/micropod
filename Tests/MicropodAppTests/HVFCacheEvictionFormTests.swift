import Foundation
import MicropodCore
import XCTest

@testable import MicropodApp

/// Settings › Caches: the form reads the policy in force and writes only
/// what it shows over it, "Trim now" asks for the policy's own targets and
/// never for a sweep of every idle unit, and usage is summed per scope.
@MainActor
final class HVFCacheEvictionFormTests: XCTestCase {
    private let policy = Micropod_V1_CachePolicy.with {
        $0.maxBytes = 28 << 30
        $0.minFreeBytes = 6 << 30
        $0.maxAgeDays = 30
        $0.eviction = .with {
            $0.unitCapPct = 40
            $0.lowWaterPct = 80
            $0.liveTrimIdleSeconds = 8 * 3600
            $0.protectedScopes = ["main", "release-*"]
            $0.scopes = ["ci": .with { $0.priority = -5 }]
        }
    }

    func testTheFormReadsThePolicyAndWritesItsKnobsOverTheRest() throws {
        var form = HVFCacheEvictionForm(policy: policy)
        XCTAssertEqual(form.ceiling, "28g")
        XCTAssertEqual(form.minFree, "6g")
        XCTAssertEqual(form.unitCap, "40%")
        XCTAssertEqual(form.liveTrimIdleHours, 8)
        XCTAssertFalse(form.liveTrim, "live trim is off unless the policy turns it on")
        XCTAssertEqual(form.maxAgeDays, 30)
        XCTAssertEqual(form.protectedScopes, "main, release-*")

        form.unitCap = "20g"
        form.liveTrim = true
        form.liveTrimIdleHours = HVFCacheEvictionForm.defaultIdleHours
        form.ceiling = "off"
        form.protectedScopes = "main"
        let req = try form.request(over: policy)
        XCTAssertEqual(req.maxBytes, 0, "off clears the ceiling")
        XCTAssertEqual(req.minFreeBytes, 6 << 30)
        XCTAssertEqual(req.maxAgeDays, 30)
        let e = req.eviction
        XCTAssertEqual(e.unitCapBytes, 20 << 30)
        XCTAssertFalse(e.hasUnitCapPct)
        XCTAssertEqual(e.liveTrim, true)
        XCTAssertFalse(e.hasLiveTrimIdleSeconds, "the default idle age (24h) is left to its default")
        XCTAssertEqual(e.protectedScopes, ["main"])
        XCTAssertEqual(e.lowWaterPct, 80, "what the form does not show stays as it was")
        XCTAssertEqual(e.scopes["ci"]?.priority, -5)

        form.unitCap = ""
        XCTAssertFalse(try form.request(over: policy).eviction.hasUnitCapPct, "empty is the default")
        form.unitCap = "off"
        XCTAssertEqual(try form.request(over: policy).eviction.unitCapPct, 0)
        for bad in ["lots", "x%"] {
            form.unitCap = bad
            XCTAssertThrowsError(try form.request(over: policy), bad)
        }
        form.unitCap = ""
        form.minFree = "6 gigs"
        XCTAssertThrowsError(try form.request(over: policy)) { error in
            XCTAssertEqual((error as? HVFCacheEvictionForm.Invalid)?.message.hasPrefix("Minimum free"), true)
        }
        XCTAssertEqual(HVFCacheEvictionForm(policy: nil), HVFCacheEvictionForm())
    }

    func testTrimNowAsksForThePolicysTargetsAndNeverSweepsEverything() throws {
        let pressure = Micropod_V1_CachePressure.with {
            $0.state = "critical"
            $0.warnFreeBytes = 12 << 30
        }
        let req = try XCTUnwrap(HVFCacheModel.trimNowRequest(pressure: pressure, policy: policy))
        XCTAssertTrue(req.apply)
        XCTAssertEqual(req.maxBytes, 28 << 30)
        XCTAssertEqual(req.targetFreeBytes, 12 << 30)
        XCTAssertFalse(req.hasLive, "the policy decides live trim")
        let freeOnly = try XCTUnwrap(HVFCacheModel.trimNowRequest(pressure: pressure, policy: nil))
        XCTAssertFalse(freeOnly.hasMaxBytes)
        XCTAssertNil(
            HVFCacheModel.trimNowRequest(pressure: nil, policy: Micropod_V1_CachePolicy()),
            "no target to trim to: no request at all, never every idle unit")
    }

    func testScopeUsageAndJanitorText() {
        let model = HVFCacheModel(client: LocalAPIHVFCacheClient())
        model.applyForPreview(
            .with {
                $0.units = [
                    .with {
                        $0.scope = "ci"
                        $0.bytes = 64 << 30
                        $0.overCapBytes = 50 << 30
                    },
                    .with {
                        $0.scope = "ci"
                        $0.bytes = 1 << 30
                    },
                    .with {
                        $0.scope = "web"
                        $0.bytes = 2 << 30
                    },
                ]
                $0.janitor = .with {
                    $0.intervalSeconds = 300
                    $0.last = .with {
                        $0.trigger = "pressure"
                        $0.freedBytes = 50 << 30
                        $0.liveTrimmedBytes = 50 << 30
                    }
                }
            })
        XCTAssertEqual(
            model.scopeUsage,
            [
                HVFCacheScopeUsage(scope: "ci", bytes: 65 << 30, overCap: true),
                HVFCacheScopeUsage(scope: "web", bytes: 2 << 30, overCap: false),
            ])
        let janitor = try? XCTUnwrap(model.janitor)
        let text = janitor.map { CacheEvictionSettingsSection.janitorText($0, now: Date()) } ?? ""
        XCTAssertTrue(text.hasPrefix("every 5m · last pressure pass"), text)
        XCTAssertTrue(text.contains("live)"), text)
    }
}
