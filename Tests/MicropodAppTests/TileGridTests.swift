import MicropodCore
import XCTest

@testable import MicropodApp

@MainActor
final class TileGridTests: XCTestCase {
    private func columns(_ width: CGFloat, _ count: Int) -> Int {
        TileGrid.columns(width: width, count: count, minimum: 180, spacing: 12)
    }

    func testTilesFillTheirRow() {
        XCTAssertEqual(columns(1000, 4), 4, "room for five, but there are four")
        XCTAssertEqual(columns(700, 4), 2, "three would leave one alone")
        XCTAssertEqual(columns(1000, 6), 3)
        XCTAssertEqual(columns(700, 5), 3)
        XCTAssertEqual(columns(120, 4), 1)
        XCTAssertEqual(columns(1000, 0), 1)
    }

    func testTheDiskNoteLeavesItsExplanationToTheTooltip() {
        let model = MachineModel(client: FakeMachineControl())
        var status = Micropod_V1_HVFMachineStatus()
        status.installed = true
        status.diskFlush = "OS disk fsync, cache disk barrier: a power loss can corrupt the OS disk"
        model.applyForPreview(status)
        XCTAssertEqual(model.diskFlushSummary, "Disk flush OS disk fsync, cache disk barrier")
        XCTAssertEqual(
            model.diskFlushLine,
            "Disk flush OS disk fsync, cache disk barrier: a power loss can corrupt the OS disk")
    }

    func testAnAgeThatDoesNotParseShowsAsItCame() {
        XCTAssertEqual(relativeAge("soon"), "soon")
        XCTAssertEqual(relativeAge(""), "")
        XCTAssertNotEqual(relativeAge("2026-01-15T10:30:00Z"), "2026-01-15T10:30:00Z")
    }
}
