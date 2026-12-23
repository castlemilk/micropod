import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

final class Wave4CPerformanceTests: XCTestCase {
    func testReplaceNullInJSONArraysIsZeroCopyWithoutArrayNullsAndRewritesOnlyArrayElements() throws {
        // No array nulls -> nil (zero-copy fast path).
        let clean = Data(
            #"{"schema":"micropod.stats.v1","latest":{"cpu_cores":null,"mem_bytes":1024},"note":"[null]"}"#.utf8)
        XCTAssertNil(HVFMachineClient.replaceNullInJSONArrays(clean))

        // Already-quoted "NaN" from Wave 4B guest -> nil (zero-copy fast path).
        let wave4b = Data(
            #"{"schema":"micropod.stats.v1","series":{"cpu_cores":["NaN",1.25,"NaN"],"count":3}}"#.utf8)
        XCTAssertNil(HVFMachineClient.replaceNullInJSONArrays(wave4b))

        // Legacy null inside arrays -> rewritten to "NaN", while object nulls & string literals stay intact.
        let legacy = Data(
            #"{"schema":"micropod.stats.v1","latest":{"cpu_cores":null},"containers":[{"id":"a","latest":{"pids":null},"series":{"cpu_cores":[null, 1.5, null]}}],"escaped":"\"[null]\""}"#
                .utf8)
        let rewritten = try XCTUnwrap(HVFMachineClient.replaceNullInJSONArrays(legacy))
        let text = String(decoding: rewritten, as: UTF8.self)
        XCTAssertTrue(text.contains(#""latest":{"cpu_cores":null}"#), text)
        XCTAssertTrue(text.contains(#""latest":{"pids":null}"#), text)
        XCTAssertTrue(text.contains(#""cpu_cores":["NaN", 1.5, "NaN"]"#), text)
        XCTAssertTrue(text.contains(#""escaped":"\"[null]\"""#), text)
    }

    func testDecodeEngineStatsFastPathAndLegacyParity() throws {
        let wave4bBody = Data(
            """
            {
              "schema": "micropod.stats.v1",
              "sampled_unix_ms": 1796037375005,
              "interval_seconds": 5,
              "containers": [{
                "id": "abc123",
                "name": "worker",
                "state": "running",
                "latest": {"t_unix_ms": 1796037375005, "cpu_cores": null, "mem_bytes": 4096},
                "series": {"start_unix_ms": 1796037370000, "step_ms": 5000, "count": 2, "cpu_cores": ["NaN", 1.5]}
              }]
            }
            """.utf8)
        let decoded = try HVFMachineClient.decodeEngineStats(
            wave4bBody, as: Micropod_V1_EngineContainerStatsList.self)
        XCTAssertEqual(decoded.containers.count, 1)
        XCTAssertFalse(decoded.containers[0].latest.hasCpuCores)
        XCTAssertEqual(decoded.containers[0].latest.memBytes, 4096)
        XCTAssertTrue(decoded.containers[0].series.cpuCores[0].isNaN)
        XCTAssertEqual(decoded.containers[0].series.cpuCores[1], 1.5, accuracy: 1e-6)

        // Schema mismatch still throws StatsUnavailable.
        let wrongSchema = Data(#"{"schema":"micropod.stats.v99","containers":[]}"#.utf8)
        XCTAssertThrowsError(
            try HVFMachineClient.decodeEngineStats(wrongSchema, as: Micropod_V1_EngineContainerStatsList.self)
        ) { err in
            guard let statsErr = err as? HVFMachineClient.StatsUnavailable else {
                return XCTFail("expected StatsUnavailable, got \(err)")
            }
            XCTAssertEqual(statsErr.code, .unavailable)
            XCTAssertTrue(statsErr.message.contains("micropod.stats.v99"))
        }

        // Non-object JSON throws StatsUnavailable.
        XCTAssertThrowsError(
            try HVFMachineClient.decodeEngineStats(Data("[]".utf8), as: Micropod_V1_EngineContainerStatsList.self)
        ) { err in
            XCTAssertTrue(err is HVFMachineClient.StatsUnavailable)
        }
    }

    func testFastRFC3339UTCMatchesISO8601DateFormatter() {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        let timestamps: [Int64] = [0, 1_709_164_800, 1_735_689_599, 1_796_037_375]
        for ts in timestamps {
            let date = Date(timeIntervalSince1970: TimeInterval(ts))
            XCTAssertEqual(DockerResources.rfc3339UTC(date), formatter.string(from: date))
            XCTAssertEqual(DockerResources.rfc3339UTC(seconds: ts), formatter.string(from: date))
        }
    }

    func testContainerIndexRefreshFastPathDetectsCrossProcessChange() throws {
        let root = URL(fileURLWithPath: "/tmp/mphvf-w4c-\(UUID().uuidString.prefix(8))")
        defer { try? FileManager.default.removeItem(at: root) }
        let layout = HVFMachineLayout(root: root)
        try FileManager.default.createDirectory(at: layout.runDirectory, withIntermediateDirectories: true)

        let store = HVFContainerIndexStore(layout: layout)
        let t0 = Date(timeIntervalSince1970: 1_796_000_000)
        store.refresh(from: [("id-1", "web")], listedAt: t0)
        let stat1 = try FileManager.default.attributesOfItem(atPath: layout.containerIndex.path)
        let ino1 = stat1[.systemFileNumber] as? UInt64

        // Identical listing hits unchanged fast path (no rewrite, same inode).
        store.refresh(from: [("id-1", "web")], listedAt: t0.addingTimeInterval(5))
        let stat2 = try FileManager.default.attributesOfItem(atPath: layout.containerIndex.path)
        XCTAssertEqual(stat2[.systemFileNumber] as? UInt64, ino1)

        // Simulated cross-process atomic update changes inode -> next refresh sees it and updates.
        var external = HVFContainerIndex()
        external.record(id: "id-external", name: "db", at: t0.addingTimeInterval(1))
        try HVFFiles.writeAtomically(HVFContainerIndexStore.encoder.encode(external), to: layout.containerIndex)
        store.refresh(from: [("id-1", "web")], listedAt: t0.addingTimeInterval(10))
        let loaded = store.load()
        XCTAssertEqual(loaded.containers.map(\.id), ["id-1"])
    }
}
