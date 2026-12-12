import AppKit
import MicropodCore
import MicropodSharedFS
import SwiftUI
import XCTest

@testable import MicropodApp

/// Deterministic CI cache inventory view-model and scrollability checks.
@MainActor
final class CICacheInventorySnapshotTests: XCTestCase {
    func testCacheViewportIsScrollableAtNarrowWidthAndRetainsCIInventory() throws {
        let fixture = try AppTestCLI.makeMock()
        defer { AppTestCLI.cleanUp(fixture) }
        let store = AppStore(dependencies: AppDependencies(client: fixture.client))
        store.cacheStore.applyForPreview(nil, error: "Build context snapshot unavailable.")
        let ci = preview()
        store.ciCacheStore.applyForPreview(ci.inventory, telemetry: ci.telemetry)
        XCTAssertEqual(store.ciCacheStore.inventory?.volumes.count, 2)
        XCTAssertEqual(store.ciCacheStore.inventory?.volumes.first?.allocatedBytes, 51 << 30)
        XCTAssertEqual(store.ciCacheStore.telemetry?.attempts.last?.report.proxy?.localHits, 75)

        let hosting = NSHostingView(
            rootView: CacheView(store: store)
                .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
                .padding(24)
                .environment(\.colorScheme, .light)
                .environment(\.locale, Locale(identifier: "en")))
        hosting.sizingOptions = []
        hosting.frame = NSRect(x: 0, y: 0, width: 720, height: 820)
        let window = NSWindow(
            contentRect: hosting.frame, styleMask: [.borderless], backing: .buffered, defer: false)
        window.contentView = hosting
        window.orderBack(nil)
        defer { window.orderOut(nil) }
        hosting.layoutSubtreeIfNeeded()
        hosting.display()
        let scroll = try XCTUnwrap(firstScrollView(in: hosting))
        let document = try XCTUnwrap(scroll.documentView)
        XCTAssertGreaterThan(
            document.bounds.height - scroll.contentView.bounds.height, 0,
            "Cache content must be scrollable at a narrow window width")
    }

    func testAttributedProducerResolutionAndLateSaveOutcomes() throws {
        let cache = preview()
        let identity = String(repeating: "a", count: 64)
        let time = ISO8601DateFormatter().string(from: Date())
        let store: [String: Any] = [
            "cacheId": identity, "volumeName": "cf-cache-example", "resolveMs": 0,
            "ecosystem": "go", "kind": "build", "mountPath": "/cache/go", "golden": "hit", "commit": "queued",
        ]
        let job: [String: Any] = [
            "attemptId": "job-example", "nodeId": "build", "projectId": "example-project",
            "runId": "run-example", "runnerId": "rig-example", "observedAt": time,
            "report": [
                "stores": [store],
                "proxy": [
                    "requests": 100, "localHits": 75,
                    "upstreamFetches": 25, "upstreamMetadataFetches": 0,
                    "upstreamBytes": 33554432, "servedBytes": 134217728,
                ],
            ],
        ]
        func save(_ outcome: String, clone: String) -> [String: Any] {
            [
                "attemptId": "job-example", "nodeId": "build", "projectId": "example-project", "runId": "run-example",
                "runnerId": "rig-example", "observedAt": time,
                "save": [
                    "cacheId": identity, "volumeName": "cf-cache-example", "containerId": clone,
                    "outcome": outcome, "durationMs": 24, "finishedAt": time, "allocatedBytes": 1073741824,
                ],
            ]
        }
        let data = try JSONSerialization.data(withJSONObject: [
            "ok": true, "metrics": [], "attempts": [job],
            "saves": [save("committed", clone: "clone-a"), save("unknown", clone: "clone-b")],
        ])
        let telemetry = try CICacheTelemetry.decode(data, receivedAt: Date())
        cache.applyForPreview(cache.inventory, telemetry: telemetry)
        XCTAssertEqual(telemetry.attempts.first?.report.stores.first?.resolveMs, 0)
        XCTAssertEqual(telemetry.saveReports(for: .init()).count, 2)
        XCTAssertEqual(CICacheRecentActivity.observations(telemetry, selection: .init()).first?.saveCost, 48)
    }

    func testJobWithUnknownProxyAndColdStore() throws {
        let cache = preview()
        let source = try XCTUnwrap(cache.telemetry)
        cache.applyForPreview(
            cache.inventory,
            telemetry: CICacheTelemetry(
                receivedAt: source.receivedAt, counters: [], attempts: Array(source.attempts.prefix(1))))
        XCTAssertNil(cache.telemetry?.attempts.first?.report.proxy)
        XCTAssertEqual(cache.telemetry?.attempts.first?.report.stores.first?.golden, "cold")
    }

    func testDurableHistoryWithRestartLossAndUnavailableProtection() throws {
        let page = try CICacheHistoryPage.decode(
            Data(
                """
                {"schemaVersion":"cache-history-v1","historyId":"00000000-0000-0000-0000-000000000001",
                 "sessionId":"00000000-0000-0000-0000-000000000002","createdAt":"2026-10-08T22:00:00Z",
                 "lastSequence":2,"sessions":2,"evictedRecords":9,"lostRecords":3,"retainedBytes":1024,
                 "retainedRecords":2,"status":"available","complete":false,"leaseCoverage":"unavailable",
                 "coverageReasons":["partial-instrumentation","restart-gap-unmeasured","retention-truncated","no-authoritative-lease-snapshot"],
                 "pendingRecords":2,"unpersistedLoss":1,"oldestSequence":1,"nextAfter":2,"truncatedBefore":true,
                 "events":[{"sequence":1,"sessionId":"00000000-0000-0000-0000-000000000002",
                  "recordedAt":"2026-10-08T22:00:00Z","kind":"attempt",
                  "attempt":{"runnerId":"rig-fixture","projectId":"alpha","runId":"run-fixture",
                   "attemptId":"attempt-fixture","nodeId":"build","observedAt":"2026-10-08T22:00:00Z",
                   "report":{"trust":"trusted","stores":[{"kind":"volume","mountPath":"/cache","golden":"hit",
                    "cacheId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","volumeName":"cf-cache-node-fixture","resolveMs":0}]}}},
                  {"sequence":2,"sessionId":"00000000-0000-0000-0000-000000000002","recordedAt":"2026-10-08T22:00:00Z","kind":"save",
                   "save":{"runnerId":"rig-fixture","projectId":"alpha","runId":"run-fixture","attemptId":"attempt-fixture","nodeId":"build",
                    "save":{"cacheId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","volumeName":"cf-cache-node-fixture",
                     "containerId":"job-fixture","outcome":"unknown","durationMs":2,"finishedAt":"2026-10-08T22:00:00Z"}}}]}
                """.utf8))
        var state = CICacheHistoryState()
        state.historyId = page.historyId
        state.sessionId = page.sessionId
        state.after = 2
        state.events = page.events ?? []
        state.summary = page
        state.sampledAt = Date()
        state.gaps = ["producer-restart-gap", "producer-retention-truncated", "producer-observations-lost"]
        let history = CICacheHistorySnapshot(state: state, error: nil, persisted: true, traversalLimited: true)
        let cache = CICacheStore()
        cache.applyForPreview(nil, history: history)
        XCTAssertEqual(history.retentionBlockers.count, 2)
        XCTAssertNil(history.telemetry.saves.first?.save.acknowledgedAllocation)
    }

    private func preview(stale: Bool = false) -> CICacheStore {
        let date = Date().addingTimeInterval(stale ? -300 : 0)
        let golden = Micropod_V1_Volume.with {
            $0.id = "cf-cache-trusted-docker-example-volume"
            $0.format = "ext4"
            $0.sizeBytes = 300 << 30
            $0.allocatedBytes = 51 << 30
            $0.source = "/fixture/volumes/\($0.id)/volume.img"
            $0.labels = [
                "cuttle.project": "example-project",
                "cuttle.owner": "local-rig:/Users/example/.cuttlefish/runner-state",
                "cuttle.ecosystem": "docker",
                "cuttle.key": "example-lock-digest", "cuttle.scope": "project", "cuttle.trust": "trusted",
            ]
        }
        var unknown = golden
        unknown.id = "cf-cache-trusted-build-allocation-not-reported"
        unknown.sizeBytes = 124 << 30
        unknown.allocatedBytes = 0
        unknown.source = "/fixture/volumes/\(unknown.id)/volume.img"
        let job = Micropod_V1_Container.with {
            $0.id = "cf-attempt-01"
            $0.state = "running"
            $0.mounts = [.with { $0.source = "/fixture/volume-clones/cf-attempt-01/\(golden.id).img" }]
        }
        let snapshot = CICacheInventorySnapshot(
            read: CICacheRead(volumes: [golden, unknown], containers: [job], truncated: false),
            sourceID: "local/native", measuredAt: date)
        let time = ISO8601DateFormatter().string(from: date)
        let values: [(String, Double, [String: String])] = [
            ("cache_volume_total", 42, ["outcome": "hit", "project": "example-project"]),
            ("cache_volume_total", 8, ["outcome": "created", "project": "example-project"]),
            ("cache_store_total", 30, ["outcome": "hit"]),
            ("cache_store_total", 7, ["outcome": "cold"]),
            ("cache_store_total", 3, ["outcome": "seeded"]),
            ("depcache_requests_total", 75, ["tier": "local", "eco": "go"]),
            ("depcache_requests_total", 25, ["tier": "upstream", "eco": "go"]),
            ("depcache_requests_total", 2, ["tier": "error", "eco": "go"]),
            ("depcache_bytes_total", Double(128 << 20), ["source": "local", "eco": "go"]),
            ("depcache_bytes_total", Double(32 << 20), ["source": "upstream", "eco": "go"]),
        ]
        let counters = values.map { name, value, attributes in
            CICacheCounter(name: name, type: "counter", value: value, capturedAt: time, attributes: attributes)
        }
        let attempts = try! CICacheTelemetry.decode(
            Data(
                #"{"ok":true,"metrics":[],"attempts":[{"attemptId":"job-without-proxy-report","nodeId":"test","report":{"stores":[{"kind":"build","ecosystem":"go","mountPath":"/cache/go","golden":"cold","commit":"not-committed"}]}},{"attemptId":"warm-install-job","nodeId":"install","report":{"stores":[{"kind":"dep","ecosystem":"npm","mountPath":"/cache/npm","golden":"hit","commit":"queued"}],"proxy":{"requests":100,"localHits":75,"upstreamFetches":25,"upstreamMetadataFetches":0,"upstreamBytes":33554432,"servedBytes":134217728}}}]}"#
                    .utf8), receivedAt: date
        ).attempts
        let cache = CICacheStore()
        cache.applyForPreview(
            snapshot, telemetry: CICacheTelemetry(receivedAt: date, counters: counters, attempts: attempts))
        return cache
    }

    private func firstScrollView(in view: NSView) -> NSScrollView? {
        if let scroll = view as? NSScrollView { return scroll }
        for child in view.subviews {
            if let scroll = firstScrollView(in: child) { return scroll }
        }
        return nil
    }
}
