import XCTest

@testable import MicropodRuntime

final class RuntimeTraceContextTests: XCTestCase {
    func testOnlyValidTraceHeadersReachDocker() async {
        let parent = "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"
        let valid = await RuntimeTraceContext.withTraceparent(parent) {
            DockerClient.head(
                "POST", "/containers/create", query: [:], bodyLength: nil,
                traceparent: RuntimeTraceContext.traceparent)
        }
        XCTAssertTrue(valid.contains("traceparent: \(parent)\r\n"))
        let invalid = DockerClient.head(
            "POST", "/containers/create", query: [:], bodyLength: nil,
            traceparent: "\(parent)\r\nX-Danger: x")
        XCTAssertFalse(invalid.contains("X-Danger"))
        XCTAssertNil(RuntimeTraceContext.traceparent)
    }
}
