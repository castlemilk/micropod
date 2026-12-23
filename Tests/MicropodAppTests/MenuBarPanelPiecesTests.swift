import MicropodCore
import XCTest

@testable import MicropodApp

@MainActor
final class MenuBarPanelPiecesTests: XCTestCase {
    func testTheMachinesReadings() throws {
        var capacity = try RigFixture.capacity()
        capacity.cpus = 12
        capacity.memoryBytes = 24_000_000_000
        capacity.usage.cpuBusyFraction = 0.31
        capacity.usage.cpuBusyCpus = 3.7
        capacity.usage.memoryUsedBytes = 23_000_000_000
        capacity.osDisk.totalBytes = 100_000_000_000
        capacity.osDisk.freeBytes = 60_000_000_000
        capacity.cacheDisk.totalBytes = 100_000_000_000
        capacity.cacheDisk.freeBytes = 98_000_000_000
        let readings = PanelReading.machine(capacity)
        XCTAssertEqual(readings.map(\.title), ["CPU", "Memory", "Disk"])
        XCTAssertEqual(readings.map(\.value), ["31%", "96%", "40%"], "the fuller disk")
        XCTAssertEqual(readings.first?.detail, "3.7 of 12 cores")
        XCTAssertEqual(PanelReading.machine(nil), [])
    }

    func testAnAmountNamesASharedUnitOnce() {
        XCTAssertEqual(PanelReading.amount(9_000_000_000, of: 24_000_000_000), "9 of 24 GB")
        XCTAssertEqual(PanelReading.amount(900_000_000, of: 24_000_000_000), "900 MB of 24 GB")
        XCTAssertEqual(PanelReading.percent(1.4), "100%")
    }

    func testTheBusiestComeFirst() {
        let items = [
            PanelWorkload(id: "a", name: "idle"), PanelWorkload(id: "b", name: "web", cores: 0.2),
            PanelWorkload(id: "c", name: "build", cores: 3), PanelWorkload(id: "d", name: "api", cores: 0.2),
        ]
        XCTAssertEqual(items.sorted(by: PanelWorkload.busier).map(\.name), ["build", "api", "web", "idle"])
        XCTAssertEqual(
            PanelWorkload(id: "e", name: "x", cores: 0.5, memoryBytes: 2_000_000_000).fullText, "0.50 cores · 2 GB")
        XCTAssertEqual(PanelNotice.sentence("memory pressure is high"), "Memory pressure is high")
    }
}
