import Foundation
import MicropodCore
import XCTest

@testable import MicropodCLI

/// A runtime helper that answers from a script, recording every request.
private actor ScriptedHelper {
    enum Step {
        case reply(IsolatedRuntimeStorageReport)
        case timeout
    }
    private var steps: [Step]
    private(set) var requests: [IsolatedRuntimeRequest] = []
    init(_ steps: [Step]) { self.steps = steps }
    func next(_ request: IsolatedRuntimeRequest) throws -> IsolatedRuntimeStatus {
        requests.append(request)
        guard !steps.isEmpty else { throw MicropodError.message("asked once too often") }
        switch steps.removeFirst() {
        case .timeout: throw RuntimeHelperTimedOut()
        case .reply(let report):
            var status = IsolatedRuntimeStatus(phase: "idle")
            status.storage = report
            return status
        }
    }
}

/// `micropod runtime prune` and the dedicated-runtime part of `micropod df`.
final class RuntimeStorageCommandsTests: XCTestCase {
    private let digest = "a24808cb202318fa1c3bbee0c6c6887fe1225fe899d7b687a0ddd939bd6573f8"

    private func report(removed: [IsolatedRuntimeStorageReport.Item]? = nil) -> IsolatedRuntimeStorageReport {
        var report = IsolatedRuntimeStorageReport(
            items: [
                .init(
                    kind: "apple-runtime", name: "1.5.0-\(digest)-93197F49-FB7B-4617-962A-F5AD7EE76108",
                    bytes: 423_000_000, keptFor: ["serving", "rollback"]),
                .init(
                    kind: "apple-runtime", name: "1.5.0-\(digest)-010A0037-1D7D-4639-B961-C6CB930C3428",
                    bytes: 423_000_000, keptFor: []),
                .init(kind: "tool", name: String(repeating: "c", count: 64), bytes: 80_000_000, keptFor: ["worker"]),
                .init(kind: "staging", name: "ABC", bytes: 1_000_000, keptFor: []),
            ], complete: true)
        report.removed = removed
        report.removedBytes = removed.map { $0.reduce(0) { $0 + $1.bytes } }
        return report
    }

    func testNamesAreShortenedWithoutLosingWhichCopyItIs() {
        XCTAssertEqual(
            RuntimeStorageCommands.shortName("1.5.0-\(digest)-93197F49-FB7B-4617-962A-F5AD7EE76108"),
            "1.5.0-a24808cb2023-93197F49")
        XCTAssertEqual(RuntimeStorageCommands.shortName("1.5.0-\(digest)"), "1.5.0-a24808cb2023")
        XCTAssertEqual(
            RuntimeStorageCommands.shortName(
                String(repeating: "c", count: 64) + "-" + String(repeating: "d", count: 64)),
            "cccccccccccc-dddddddddddd")
        XCTAssertEqual(RuntimeStorageCommands.shortName("notes.txt"), "notes.txt")
    }

    func testDryRunSaysWhatIsKeptAndHowToReclaimTheRest() {
        let text = RuntimeStorageCommands.render(report(), dryRun: true)
        XCTAssertTrue(text.contains("serving, rollback"), text)
        XCTAssertTrue(text.contains("nothing: reclaimable"), text)
        XCTAssertTrue(text.contains("Reclaim it: micropod runtime prune"), text)
        XCTAssertFalse(text.contains("Removed"), text)

        // Measured without the helper: nothing is called reclaimable for sure.
        var local = report()
        local.complete = false
        let partial = RuntimeStorageCommands.render(local, dryRun: true)
        XCTAssertTrue(partial.contains("no readable record"), partial)
        XCTAssertTrue(partial.contains("up to"), partial)
        XCTAssertFalse(partial.contains("nothing: reclaimable"), partial)
        XCTAssertFalse(partial.contains("Reclaim it"), partial)
    }

    func testPruneListsWhatItRemoved() {
        let gone = report().items.filter(\.reclaimable)
        let text = RuntimeStorageCommands.render(report(removed: gone), dryRun: false)
        XCTAssertTrue(text.contains("Removed 2 item(s)"), text)
        XCTAssertTrue(text.contains("apple-runtime 1.5.0-a24808cb2023-010A0037"), text)
        XCTAssertFalse(text.contains("Reclaim it"), text)
        XCTAssertTrue(
            RuntimeStorageCommands.render(report(removed: []), dryRun: false).contains("Removed nothing."))
    }

    func testAnItemThatCouldNotBeRemovedFailsTheCommandByName() throws {
        let gone = report().items.filter(\.reclaimable)
        var partial = report(removed: [gone[0]])
        partial.failed = [.init(kind: "staging", name: "ABC", error: "ABC changed while it was removed")]
        let text = RuntimeStorageCommands.render(partial, dryRun: false)
        XCTAssertTrue(text.contains("Not removed:"), text)
        XCTAssertTrue(text.contains("staging ABC: ABC changed while it was removed"), text)
        XCTAssertThrowsError(try RuntimeStorageCommands.requireSuccess(partial, dryRun: false)) { error in
            XCTAssertTrue(error.localizedDescription.contains("staging ABC"), error.localizedDescription)
        }
        XCTAssertNoThrow(try RuntimeStorageCommands.requireSuccess(report(removed: gone), dryRun: false))
        XCTAssertNoThrow(try RuntimeStorageCommands.requireSuccess(partial, dryRun: true))

        // A prune that did not run, or stopped early, fails with its reason.
        var waiting = report(removed: [])
        waiting.incomplete = true
        waiting.note = "Nothing was pruned: a runtime operation is in progress"
        XCTAssertThrowsError(try RuntimeStorageCommands.requireSuccess(waiting, dryRun: false)) { error in
            XCTAssertEqual(error.localizedDescription, waiting.note)
        }
    }

    // The helper prunes off its request path: the command asks again with
    // the same operation until the outcome comes back, and a reply that
    // times out is asked again rather than reported as a failure.
    func testAPruneIsAskedAgainUntilItFinishes() async throws {
        let gone = report().items.filter(\.reclaimable)
        var progressing = report(removed: [gone[0]])
        progressing.inProgress = true
        progressing.note = "Pruning: removed 1 of 2 item(s)"
        let script = ScriptedHelper([
            .reply(progressing), .timeout, .reply(progressing), .reply(report(removed: gone)),
        ])
        var lines: [String] = []
        let outcome = try await RuntimeStorageCommands.helperReport(
            prune: true, call: { try await script.next($0) }, pollInterval: .milliseconds(1),
            progress: { lines.append($0) })
        XCTAssertEqual(outcome.removed, gone)
        XCTAssertNil(outcome.inProgress)
        let requests = await script.requests
        XCTAssertEqual(requests.count, 4)
        XCTAssertEqual(Set(requests.map(\.operation)).count, 1, "One prune, asked about again")
        XCTAssertTrue(requests.allSatisfy { $0.action == .prune })
        XCTAssertEqual(lines.filter { $0.hasPrefix("Pruning: removed 1 of 2") }.count, 2, "\(lines)")
        XCTAssertTrue(lines.contains { $0.contains("has not answered yet") }, "\(lines)")

        // A helper still removing at the limit is not called timed out.
        let endless = ScriptedHelper(Array(repeating: .reply(progressing), count: 50))
        do {
            _ = try await RuntimeStorageCommands.helperReport(
                prune: true, call: { try await endless.next($0) }, waitLimit: .milliseconds(20),
                pollInterval: .milliseconds(5))
            XCTFail("Waited forever")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("finishes on its own"), error.localizedDescription)
            XCTAssertFalse(error.localizedDescription.contains("timed out"), error.localizedDescription)
        }

        // A dry run is one read: a timeout is the caller's to handle.
        let dry = ScriptedHelper([.timeout])
        do {
            _ = try await RuntimeStorageCommands.helperReport(prune: false, call: { try await dry.next($0) })
            XCTFail("A dry run retried")
        } catch {
            XCTAssertTrue(error is RuntimeHelperTimedOut)
        }
    }

    func testDfSummarisesByTypeAndBoundsWhatItCouldNotRead() throws {
        let text = RuntimeStorageCommands.dfText(report(), source: "helper")
        XCTAssertTrue(text.contains("DEDICATED APPLE RUNTIME"), text)
        XCTAssertTrue(text.contains("apple-runtime"), text)
        XCTAssertTrue(text.contains("Cleanup: micropod runtime prune"), text)
        XCTAssertFalse(text.contains("up to"), text)

        var local = report()
        local.complete = false
        local.note = "measured without the helper"
        let partial = RuntimeStorageCommands.dfText(local, source: "local")
        XCTAssertTrue(partial.contains("up to"), partial)
        XCTAssertTrue(partial.contains("measured without the helper"), partial)

        let json = RuntimeStorageCommands.dfJSON(report(), source: "helper")
        XCTAssertEqual(json["source"] as? String, "helper")
        XCTAssertEqual(json["reclaimableBytes"] as? Int, 424_000_000)
        XCTAssertNotNil(try JSONSerialization.data(withJSONObject: json))
    }

    func testLocalReportReadsOnlyWhatAnAccountCanAndNeverClaimsToBeComplete() throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("rsc-" + UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let versions = root.appendingPathComponent("apple/versions")
        let serving = ManagedRuntimeLocation.Selection(version: "1.5.0", packageSHA256: digest, incarnation: UUID())
        let abandoned = ManagedRuntimeLocation.Selection(version: "1.5.0", packageSHA256: digest, incarnation: UUID())
        for selection in [serving, abandoned] {
            try FileManager.default.createDirectory(
                at: versions.appendingPathComponent(selection.directoryName + "/bin"),
                withIntermediateDirectories: true)
            try Data(repeating: 1, count: 8192).write(
                to: versions.appendingPathComponent(selection.directoryName + "/bin/container"))
        }
        try JSONEncoder().encode(
            IsolatedRuntimeAPIConfiguration(
                instance: UUID(), selection: serving, executableSHA256: String(repeating: "e", count: 64))
        ).write(to: root.appendingPathComponent("api-configuration.json"))

        XCTAssertNil(RuntimeHostStorage.localReport(root: root.appendingPathComponent("absent")))
        // Configurations are trusted only when root owns them, as the
        // installed ones are; here nothing is attributed, so both count.
        let local = try XCTUnwrap(RuntimeHostStorage.localReport(root: root))
        XCTAssertFalse(local.complete)
        XCTAssertNotNil(local.note)
        XCTAssertEqual(local.items.filter { $0.kind == "apple-runtime" }.count, 2)
        XCTAssertGreaterThanOrEqual(local.totalBytes, 16384)
    }
}
