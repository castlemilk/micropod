import Foundation
import XCTest

@testable import MicropodRuntime

/// `micropod machine status` reads the engine's unreferenced anonymous
/// volumes (`GET /micropod/volumes/anonymous`) and says how many there are,
/// when they go and what the engine removed.
final class HVFAnonymousVolumesTests: XCTestCase {
    func testTheEnginesReportDecodesAndReads() throws {
        let body = #"{"dangling":2,"oldest_dangling_seconds":1500,"remove_after_seconds":3600,"removed":7,"failed":0}"#
        let report = try JSONDecoder().decode(HVFAnonymousVolumes.self, from: Data(body.utf8))
        XCTAssertEqual(
            report,
            HVFAnonymousVolumes(
                dangling: 2, oldestDanglingSeconds: 1500, removeAfterSeconds: 3600, removed: 7, failed: 0))
        XCTAssertEqual(
            report.summary,
            "2 anonymous unreferenced (removed after 1h unreferenced); oldest 25m; 7 removed since the engine started")
    }

    func testNoneUnreferencedAndFailedRemovalsRead() {
        let report = HVFAnonymousVolumes(
            dangling: 0, oldestDanglingSeconds: 0, removeAfterSeconds: 3600, removed: 0, failed: 1)
        XCTAssertEqual(
            report.summary,
            "0 anonymous unreferenced (removed after 1h unreferenced); 0 removed since the engine started; 1 removals failed (the engine log says why)"
        )
    }
}
