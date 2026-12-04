import Foundation
import Synchronization
import XCTest

@testable import MicropodRuntime

/// `micropod setup --events` lines and the disk image download's progress
/// line: what the CLI writes is what the app reads back.
final class HVFSetupProgressTests: XCTestCase {
    func testAnEventRoundTripsThroughItsLineAndStrayLinesAreIgnored() {
        let event = HVFSetupEvent(
            kind: .result, detail: "", ok: false, failure: "OS disk: needs zstd",
            retry: "micropod setup --use --allow-download")
        let line = event.line()
        XCTAssertFalse(line.contains("\n"))
        XCTAssertEqual(HVFSetupEvent.parse(Substring(line)), event)
        XCTAssertNil(HVFSetupEvent.parse("setting up the hvf machine under /x"))
        XCTAssertNil(HVFSetupEvent.parse("{not json"))
    }

    func testTheDownloadLineReadsBackAsBytes() {
        let line = HVFDownloadProgress.line(
            reference: "docker.io/library/docker:29.9.3-dind@sha256:abc", done: 45 << 20, total: 128 << 20)
        XCTAssertEqual(line, "downloading docker:29.9.3-dind: 45 MiB of 128 MiB (35%)")
        let parsed = HVFDownloadProgress.parse(line)
        XCTAssertEqual(parsed?.done, 45 << 20)
        XCTAssertEqual(parsed?.total, 128 << 20)
        XCTAssertNil(HVFDownloadProgress.parse("pulling docker:29.9.3-dind"))
    }

    func testTheMeterReportsEveryFivePercentOrOnceASecondAndAlwaysTheEnd() {
        let lines = Mutex<[String]>([])
        let clock = Mutex(ContinuousClock.now)
        let meter = HVFDownloadProgress.Meter(
            reference: "docker:29.9.3-dind", now: { clock.withLock { $0 } },
            report: { line in lines.withLock { $0.append(line) } })
        meter.add(total: 100 << 20)  // 0 %: the size is known, the first report
        meter.add(done: 1 << 20)  // 1 %: within a second and under +5 %
        meter.add(done: 1 << 20)  // 2 %: the same
        meter.add(done: 4 << 20)  // 6 %: +5 % since the last report
        clock.withLock { $0 += .seconds(2) }
        meter.add(done: 1 << 20)  // 7 %: a second has passed
        meter.add(done: 93 << 20)  // 100 %
        XCTAssertEqual(
            lines.withLock { $0 }.compactMap { HVFDownloadProgress.parse($0) }.map { $0.done >> 20 },
            [0, 6, 7, 100])
    }
}
