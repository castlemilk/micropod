import Darwin
import XCTest

@testable import MicropodCore

final class ContainerCLIClientTests: XCTestCase {
    func testSlowStreamConsumerFailsExplicitlyWithinMemoryBudget() async throws {
        let directoryURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("micropod-stream-overflow-\(UUID().uuidString)")
        let pidURL = directoryURL.appendingPathComponent("pid")
        let readyURL = directoryURL.appendingPathComponent("ready")
        try FileManager.default.createDirectory(at: directoryURL, withIntermediateDirectories: true)
        var needsCleanup = true
        defer {
            if needsCleanup { killProcess(recordedAt: pidURL) }
            try? FileManager.default.removeItem(at: directoryURL)
        }

        let client = ContainerCLIClient(executableURL: URL(fileURLWithPath: "/bin/sh"))
        let stream = client.stream(
            ContainerCommand(arguments: [
                "-c",
                "echo $$ > \"$1\"; touch \"$2\"; exec /bin/dd if=/dev/zero bs=65536 count=128 2>/dev/null",
                "micropod-test",
                pidURL.path,
                readyURL.path,
            ]))
        let processIsReady = try await waitForFile(at: readyURL, timeout: .seconds(30))
        XCTAssertTrue(processIsReady, "The overflow fixture must record its process ID")
        guard processIsReady else { return }

        // Do not drain until the producer has exited and been reaped. With no
        // consumer, its 64 MiB output must exceed the queue's 4 MiB bound,
        // regardless of process startup or pipe callback scheduling speed.
        let processExited = try await waitForProcessExit(recordedAt: pidURL, timeout: .seconds(30))
        needsCleanup = !processExited
        XCTAssertTrue(processExited, "Overflow must stop and reap the producer before consumption begins")
        guard processExited else { return }

        var retainedBytes = 0
        do {
            for try await chunk in stream { retainedBytes += chunk.count }
            XCTFail("Expected the slow-consumer error")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("stream buffer"))
        }
        XCTAssertLessThanOrEqual(retainedBytes, 4 * 1024 * 1024)
    }

    /// Metrics labels must be low-cardinality: verb (+ grouped sub-verb)
    /// only — never container names, ids, or flag values.
    func testMetricLabelStripsArguments() {
        XCTAssertEqual(
            ContainerCommand(arguments: ["create", "--name", "web", "alpine"]).metricLabel,
            "create")
        XCTAssertEqual(
            ContainerCommand(arguments: ["list", "--all", "--format", "json"]).metricLabel,
            "list")
        XCTAssertEqual(
            ContainerCommand(arguments: ["image", "list", "--format", "json"]).metricLabel,
            "image list")
        XCTAssertEqual(
            ContainerCommand(arguments: ["system", "start", "--disable-kernel-install"])
                .metricLabel,
            "system start")
        XCTAssertEqual(
            ContainerCommand(arguments: ["inspect", "bench-abc123"]).metricLabel,
            "inspect")
        XCTAssertEqual(
            ContainerCommand(arguments: ["image"]).metricLabel, "image")
    }

    func testPreCancelledRunDoesNotSpawnProcess() async throws {
        let markerURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("micropod-pre-cancelled-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: markerURL) }

        let client = ContainerCLIClient(executableURL: URL(fileURLWithPath: "/bin/sh"))
        let task = Task {
            withUnsafeCurrentTask { $0?.cancel() }
            return try await client.run(
                ContainerCommand(
                    arguments: ["-c", "touch \"$1\"", "micropod-test", markerURL.path]))
        }

        do {
            _ = try await task.value
            XCTFail("Expected cancellation")
        } catch is CancellationError {
            // Expected.
        } catch {
            XCTFail("Expected CancellationError, got \(error)")
        }
        XCTAssertFalse(
            FileManager.default.fileExists(atPath: markerURL.path),
            "A pre-cancelled run must not spawn the process")
    }

    func testCancelledControllerDoesNotLaunchShellSideEffect() throws {
        let markerURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("micropod-cancelled-controller-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: markerURL) }

        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/bin/sh")
        process.arguments = ["-c", "touch \"$1\"", "micropod-test", markerURL.path]

        let controller = ProcessCancellationController()
        controller.cancel()

        XCTAssertThrowsError(try controller.launch(process)) { error in
            XCTAssertTrue(error is CancellationError)
        }
        XCTAssertFalse(
            FileManager.default.fileExists(atPath: markerURL.path),
            "Cancellation must close the spawn gate before launching the shell")
    }

    func testCompletedProcessIsNotClassifiedAsCancelled() throws {
        let controller = ProcessCancellationController()
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/usr/bin/true")
        try controller.launch(process)
        process.waitUntilExit()

        // Model cancellation arriving after the worker has already observed a
        // natural exit but before it publishes the result.
        controller.cancel()

        XCTAssertFalse(controller.shouldCancel(process))
        XCTAssertEqual(
            controller.outcome(
                exitCode: process.terminationStatus,
                cancelledWhileRunning: false,
                timedOut: false),
            .exited(0))
    }

    func testCancellingRunTerminatesProcessPromptly() async throws {
        let directoryURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("micropod-run-ready-\(UUID().uuidString)")
        let pidURL = directoryURL.appendingPathComponent("pid")
        let readyURL = directoryURL.appendingPathComponent("ready")
        try FileManager.default.createDirectory(at: directoryURL, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directoryURL) }

        let client = ContainerCLIClient(executableURL: URL(fileURLWithPath: "/bin/sh"))
        let task = Task {
            try await client.run(
                ContainerCommand(
                    arguments: [
                        "-c",
                        "echo $$ > \"$1\"; touch \"$2\"; exec /bin/sleep 300",
                        "micropod-test",
                        pidURL.path,
                        readyURL.path,
                    ]))
        }
        let processIsReady = try await waitForFile(at: readyURL, timeout: .seconds(30))
        XCTAssertTrue(processIsReady)

        // Bounds a regression: a run that waits for its child instead of
        // cancelling it returns only after this kill, far past the bound below.
        let fallbackKiller = Task.detached {
            do {
                try await Task.sleep(for: .seconds(15))
            } catch {
                return
            }
            killProcess(recordedAt: pidURL)
        }
        var needsCleanup = true
        defer {
            fallbackKiller.cancel()
            if needsCleanup { killProcess(recordedAt: pidURL) }
        }

        let clock = ContinuousClock()
        let cancelledAt = clock.now
        task.cancel()

        do {
            _ = try await task.value
            XCTFail("Expected cancellation")
        } catch is CancellationError {
            // Expected.
        } catch {
            XCTFail("Expected CancellationError, got \(error)")
        }
        needsCleanup = false
        // Cancellation sends TERM at once; the wrong path takes 15 s.
        XCTAssertLessThan(cancelledAt.duration(to: clock.now), .seconds(10))
    }

    func testCancellingRunForceKillsProcessThatIgnoresTermination() async throws {
        let directoryURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("micropod-term-ignore-\(UUID().uuidString)")
        let pidURL = directoryURL.appendingPathComponent("pid")
        let readyURL = directoryURL.appendingPathComponent("ready")
        try FileManager.default.createDirectory(at: directoryURL, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directoryURL) }

        let client = ContainerCLIClient(executableURL: URL(fileURLWithPath: "/bin/sh"))
        let task = Task {
            try await client.run(
                ContainerCommand(
                    arguments: [
                        "-c",
                        "trap '' TERM; echo $$ > \"$1\"; touch \"$2\"; while :; do /bin/sleep 1; done",
                        "micropod-test",
                        pidURL.path,
                        readyURL.path,
                    ]),
                timeout: .seconds(60))
        }

        let processIsReady = try await waitForFile(at: readyURL, timeout: .seconds(30))
        XCTAssertTrue(processIsReady)

        // Keep regressions bounded by forcing cleanup well after the
        // prompt-cancellation budget: a run that never sends SIGKILL returns
        // only after this kill.
        let fallbackKiller = Task.detached {
            do {
                try await Task.sleep(for: .seconds(15))
            } catch {
                return
            }
            killProcess(recordedAt: pidURL)
        }
        defer { fallbackKiller.cancel() }

        let clock = ContinuousClock()
        let cancelledAt = clock.now
        task.cancel()

        do {
            _ = try await task.value
            XCTFail("Expected cancellation")
        } catch is CancellationError {
            // Expected.
        } catch {
            XCTFail("Expected CancellationError, got \(error)")
        }
        // SIGKILL follows TERM after a short grace; the wrong path takes 15 s.
        XCTAssertLessThan(cancelledAt.duration(to: clock.now), .seconds(10))
    }

    func testCancellingStreamForceKillsProcessThatIgnoresTermination() async throws {
        let directoryURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("micropod-stream-term-ignore-\(UUID().uuidString)")
        let pidURL = directoryURL.appendingPathComponent("pid")
        let readyURL = directoryURL.appendingPathComponent("ready")
        try FileManager.default.createDirectory(at: directoryURL, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directoryURL) }

        let client = ContainerCLIClient(executableURL: URL(fileURLWithPath: "/bin/sh"))
        let stream = client.stream(
            ContainerCommand(
                arguments: [
                    "-c",
                    "trap '' TERM; echo $$ > \"$1\"; touch \"$2\"; while :; do /bin/sleep 1; done",
                    "micropod-test",
                    pidURL.path,
                    readyURL.path,
                ]))
        let consumer = Task {
            for try await _ in stream {}
        }

        let processIsReady = try await waitForFile(at: readyURL, timeout: .seconds(30))
        XCTAssertTrue(processIsReady)

        // Bound the RED path so the TERM-ignoring fixture never leaks. A stream
        // that never sends SIGKILL sees its process exit only after this kill.
        let fallbackKiller = Task.detached {
            do {
                try await Task.sleep(for: .seconds(15))
            } catch {
                return
            }
            killProcess(recordedAt: pidURL)
        }
        var needsCleanup = true
        defer {
            fallbackKiller.cancel()
            if needsCleanup { killProcess(recordedAt: pidURL) }
        }

        let clock = ContinuousClock()
        let cancelledAt = clock.now
        consumer.cancel()

        do {
            try await consumer.value
        } catch is CancellationError {
            // Expected when cancellation wins stream completion.
        } catch {
            XCTFail("Expected clean completion or CancellationError, got \(error)")
        }
        // A failure bound: returns as soon as the process is gone.
        let processExited = try await waitForProcessExit(
            recordedAt: pidURL, timeout: .seconds(30))
        needsCleanup = !processExited
        XCTAssertTrue(processExited)
        // SIGKILL follows TERM after a short grace; the wrong path takes 15 s.
        XCTAssertLessThan(cancelledAt.duration(to: clock.now), .seconds(10))
    }

    func testPreCancelledStreamDoesNotSpawnProcess() async {
        let markerURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("micropod-pre-cancelled-stream-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: markerURL) }

        let client = ContainerCLIClient(executableURL: URL(fileURLWithPath: "/bin/sh"))
        let task = Task {
            withUnsafeCurrentTask { $0?.cancel() }
            return client.stream(
                ContainerCommand(
                    arguments: ["-c", "touch \"$1\"", "micropod-test", markerURL.path]))
        }

        let stream = await task.value
        do {
            for try await _ in stream {}
            XCTFail("Expected cancellation")
        } catch is CancellationError {
            // Expected.
        } catch {
            XCTFail("Expected CancellationError, got \(error)")
        }
        XCTAssertFalse(
            FileManager.default.fileExists(atPath: markerURL.path),
            "A pre-cancelled stream must not spawn the process")
    }

    func testQuietLiveProducerDeliversSmallOutputBeforeReleaseAndDrainsItsFinalOutput() async throws {
        let directoryURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("micropod-quiet-stream-\(UUID().uuidString)")
        let pidURL = directoryURL.appendingPathComponent("pid")
        let readyURL = directoryURL.appendingPathComponent("ready")
        let releaseURL = directoryURL.appendingPathComponent("release")
        try FileManager.default.createDirectory(at: directoryURL, withIntermediateDirectories: true)
        var needsCleanup = true
        defer {
            if needsCleanup { killProcess(recordedAt: pidURL) }
            try? FileManager.default.removeItem(at: directoryURL)
        }

        let client = ContainerCLIClient(executableURL: URL(fileURLWithPath: "/bin/sh"))
        let stream = client.stream(
            ContainerCommand(arguments: [
                "-c",
                """
                echo $$ > "$1"
                printf 'first stdout\\n'
                printf 'first stderr\\n' >&2
                touch "$2"
                while [ ! -f "$3" ]; do /bin/sleep 0.01; done
                printf 'last stdout\\n'
                printf 'last stderr\\n' >&2
                exit 1
                """,
                "micropod-test",
                pidURL.path,
                readyURL.path,
                releaseURL.path,
            ]), reportExitCode: true)
        let firstOutput = expectation(description: "Both small pipe writes arrive while the producer is still alive")
        let consumer = Task {
            var text = ""
            var initialOutputDelivered = false
            var exitCode: Int32?
            do {
                for try await chunk in stream {
                    text += String(decoding: chunk, as: UTF8.self)
                    if !initialOutputDelivered, text.contains("first stdout\n"), text.contains("first stderr\n") {
                        initialOutputDelivered = true
                        firstOutput.fulfill()
                    }
                }
            } catch MicropodError.cliFailure(_, let code, _) {
                exitCode = code
            }
            return (text: text, exitCode: exitCode)
        }
        defer { consumer.cancel() }

        let processIsReady = try await waitForFile(at: readyURL, timeout: .seconds(30))
        XCTAssertTrue(processIsReady)
        guard processIsReady else { return }
        // The fixture cannot exit or write more output until this assertion
        // finishes. EOF-only readers therefore fail without a timing race.
        await fulfillment(of: [firstOutput], timeout: 30)
        XCTAssertTrue(processIsRunning(recordedAt: pidURL))
        XCTAssertFalse(FileManager.default.fileExists(atPath: releaseURL.path))
        try Data().write(to: releaseURL)
        let result = try await consumer.value
        let processExited = try await waitForProcessExit(recordedAt: pidURL, timeout: .seconds(30))
        needsCleanup = !processExited
        XCTAssertTrue(processExited)
        XCTAssertEqual(result.exitCode, 1)
        for line in ["first stdout\n", "first stderr\n", "last stdout\n", "last stderr\n"] {
            XCTAssertTrue(result.text.contains(line), "Missing pipe output: \(line)")
        }
    }

    /// Output a process writes just before it exits reaches the consumer
    /// before the stream finishes. The exit can be observed before the last
    /// pipe reads are delivered; the CLI prints its error at exit, and
    /// `ImageService.pull` reads that line to decide whether to retry.
    /// Many short processes at once make the late delivery likely.
    func testStreamYieldsOutputWrittenJustBeforeExit() async throws {
        let client = ContainerCLIClient(executableURL: URL(fileURLWithPath: "/bin/sh"))
        let command = ContainerCommand(arguments: ["-c", "echo first; echo 'Error: last' >&2; exit 1"])
        var incomplete: [String] = []
        for _ in 0..<2 {
            let outputs = await withTaskGroup(of: String.self) { group in
                for _ in 0..<25 {
                    group.addTask {
                        var text = ""
                        do {
                            for try await chunk in client.stream(command, reportExitCode: true) {
                                text += String(decoding: chunk, as: UTF8.self)
                            }
                        } catch MicropodError.cliFailure {
                        } catch {
                            return "unexpected error: \(error)"
                        }
                        return text
                    }
                }
                var all: [String] = []
                for await text in group { all.append(text) }
                return all
            }
            incomplete += outputs.filter { !($0.contains("first") && $0.contains("Error: last")) }
        }
        XCTAssertEqual(incomplete.count, 0, "streams that lost output: \(incomplete.prefix(5))")
    }

    /// A stream finishes promptly once its process has exited and closed
    /// its output — the drain adds no fixed delay. Each stream is measured
    /// against the same command run by Process alone, so a loaded machine
    /// slows both. The fastest of five must be under the bound: load slows
    /// some samples, but a fixed drain delay is in every one.
    func testStreamFinishesPromptlyAfterExit() async throws {
        let client = ContainerCLIClient(executableURL: URL(fileURLWithPath: "/bin/sh"))
        let clock = ContinuousClock()
        var overheads: [Duration] = []
        for _ in 0..<5 {
            let plain = try clock.measure {
                let process = Process()
                process.executableURL = URL(fileURLWithPath: "/bin/sh")
                process.arguments = ["-c", "echo done"]
                process.standardOutput = FileHandle.nullDevice
                try process.run()
                process.waitUntilExit()
            }
            let started = clock.now
            for try await _ in client.stream(ContainerCommand(arguments: ["-c", "echo done"])) {}
            overheads.append(started.duration(to: clock.now) - plain)
        }
        XCTAssertLessThan(
            overheads.min() ?? .zero, .milliseconds(200),
            "every stream outlasted its process: \(overheads)")
    }

    private func waitForFile(at url: URL, timeout: Duration) async throws -> Bool {
        let clock = ContinuousClock()
        let deadline = clock.now.advanced(by: timeout)
        while clock.now < deadline {
            if FileManager.default.fileExists(atPath: url.path) { return true }
            try await Task.sleep(for: .milliseconds(10))
        }
        return FileManager.default.fileExists(atPath: url.path)
    }

    private func waitForProcessExit(recordedAt url: URL, timeout: Duration) async throws -> Bool {
        let clock = ContinuousClock()
        let deadline = clock.now.advanced(by: timeout)
        while clock.now < deadline {
            if !processIsRunning(recordedAt: url) { return true }
            try await Task.sleep(for: .milliseconds(10))
        }
        return !processIsRunning(recordedAt: url)
    }
}

private func killProcess(recordedAt url: URL) {
    guard let pid = recordedPID(at: url) else { return }
    Darwin.kill(pid, SIGKILL)
}

private func processIsRunning(recordedAt url: URL) -> Bool {
    guard let pid = recordedPID(at: url) else { return false }
    errno = 0
    return Darwin.kill(pid, 0) == 0 || errno != ESRCH
}

private func recordedPID(at url: URL) -> pid_t? {
    guard let contents = try? String(contentsOf: url, encoding: .utf8) else { return nil }
    return pid_t(contents.trimmingCharacters(in: .whitespacesAndNewlines))
}
