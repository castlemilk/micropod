import Foundation
import XCTest

@testable import MicropodRuntime

/// Non-TTY exec output collection (O15). The exec's stdout/stderr pipes are
/// handed to the apiserver over XPC; collection ends on EOF of both pipes,
/// or — when some other holder keeps a write end open — on a short quiet
/// drain after the exit. No live runtime: a plain `Pipe` stands in for the
/// guest's stdio and a closure for `containerWait`.
final class ExecOutputCollectorTests: XCTestCase {

    /// The XPC fd object must not leave a descriptor behind in this process:
    /// once the message is gone and the caller closes its write end, the read
    /// end sees EOF. A leaked dup is what kept every exec waiting out the
    /// quiet window instead of returning on EOF.
    func testXPCFileHandleLeavesNoWriteEndOpenInThisProcess() throws {
        let pipe = Pipe()
        try Self.sendOverXPCMessage(pipe.fileHandleForWriting)
        try pipe.fileHandleForWriting.close()

        let fd = pipe.fileHandleForReading.fileDescriptor
        _ = fcntl(fd, F_SETFL, fcntl(fd, F_GETFL) | O_NONBLOCK)
        var byte: UInt8 = 0
        let n = read(fd, &byte, 1)
        XCTAssertEqual(n, 0, "read end must see EOF (got \(n), errno \(errno)): a write-end dup leaked")
    }

    /// Boxes the handle in a message that is released before returning.
    private static func sendOverXPCMessage(_ handle: FileHandle) throws {
        let message = XPCMessage(route: "test.fd")
        try message.set(key: "fd", value: handle)
    }

    /// Output larger than the pipe buffer, written right up to the exit, is
    /// captured in full, and the call returns on EOF without waiting out the
    /// old 100 ms quiet window.
    func testFastExitCapturesAllOutputAndReturnsOnEOF() async throws {
        let stdout = Pipe()
        let stderr = Pipe()
        let collector = ExecOutputCollector(stdout: stdout.fileHandleForReading, stderr: stderr.fileHandleForReading)

        let payload = Data((0..<(1 << 20)).map { UInt8(truncatingIfNeeded: $0) })
        let outWrite = stdout.fileHandleForWriting
        let errWrite = stderr.fileHandleForWriting
        let writer = Thread {
            outWrite.write(payload)
            errWrite.write(Data("boom\n".utf8))
            try? outWrite.close()
            try? errWrite.close()
        }
        writer.start()

        // "Process exit": the writer has finished (the pipe can't hold 1 MiB,
        // so this also proves reading runs while the process does).
        while !writer.isFinished { try await Task.sleep(for: .milliseconds(1)) }
        // A 30 s quiet window: returning well inside it is EOF's doing.
        let exited = ContinuousClock.now
        let output = await collector.finish(quiet: .seconds(30), cap: .seconds(60))
        let elapsed = ContinuousClock.now - exited

        XCTAssertEqual(output.stdout.count, payload.count)
        XCTAssertEqual(output.stdout, payload, "stdout must not be truncated")
        XCTAssertEqual(String(decoding: output.stderr, as: UTF8.self), "boom\n")
        XCTAssertLessThan(elapsed, .seconds(15), "EOF on both pipes ends collection")
    }

    /// Output that trails the exit event but precedes EOF is still captured:
    /// EOF, not the exit, is what ends collection.
    func testOutputTrailingTheExitEventIsCapturedUpToEOF() async throws {
        let stdout = Pipe()
        let stderr = Pipe()
        let collector = ExecOutputCollector(stdout: stdout.fileHandleForReading, stderr: stderr.fileHandleForReading)
        try stderr.fileHandleForWriting.close()

        let outWrite = stdout.fileHandleForWriting
        Task.detached {
            try? await Task.sleep(for: .milliseconds(30))
            outWrite.write(Data("late\n".utf8))
            try? outWrite.close()
        }
        // Failure bounds: EOF ends it as soon as the late writer closes.
        let output = await collector.finish(quiet: .seconds(30), cap: .seconds(60))
        XCTAssertEqual(String(decoding: output.stdout, as: UTF8.self), "late\n")
    }

    /// A write end held open elsewhere (never EOF) ends collection after the
    /// short quiet drain — with the data that did arrive — not the full cap.
    func testNeverEOFEndsAfterTheQuietDrain() async throws {
        let stdout = Pipe()
        let stderr = Pipe()
        let collector = ExecOutputCollector(stdout: stdout.fileHandleForReading, stderr: stderr.fileHandleForReading)
        stdout.fileHandleForWriting.write(Data("partial\n".utf8))
        // Neither write end is closed: EOF never arrives.

        // The quiet window also gives the read source time to take the
        // partial line on a busy machine; the cap is far beyond it.
        let started = ContinuousClock.now
        let output = await collector.finish(quiet: .seconds(2), cap: .seconds(60))
        let elapsed = ContinuousClock.now - started

        XCTAssertEqual(String(decoding: output.stdout, as: UTF8.self), "partial\n")
        XCTAssertGreaterThanOrEqual(elapsed, .seconds(2))
        XCTAssertLessThan(elapsed, .seconds(30), "the quiet drain bounds a never-EOF, not the 60 s cap")
        withExtendedLifetime(stdout) {}
        withExtendedLifetime(stderr) {}
    }

    /// The cap bounds a pipe that keeps producing after the exit.
    func testCapBoundsAPipeThatNeverGoesQuiet() async throws {
        let stdout = Pipe()
        let stderr = Pipe()
        let collector = ExecOutputCollector(stdout: stdout.fileHandleForReading, stderr: stderr.fileHandleForReading)
        let outWrite = stdout.fileHandleForWriting
        // Keep a late write from terminating the test runner with SIGPIPE once
        // collector.finish cancels its read source and closes its reference.
        _ = fcntl(outWrite.fileDescriptor, F_SETNOSIGPIPE, 1)
        let chatter = Task.detached {
            let chunk = Data("x".utf8)
            while !Task.isCancelled {
                do {
                    try outWrite.write(contentsOf: chunk)
                } catch {
                    break
                }
                try? await Task.sleep(for: .milliseconds(5))
            }
        }
        defer { chatter.cancel() }

        // A quiet window longer than the cap, so only the cap can end the
        // collection: a scheduler stall on a loaded CI host cannot fake a
        // quiet pipe and end it early. The 2 s cap leaves the chatter time
        // to land some output on a busy machine.
        let started = ContinuousClock.now
        let output = await collector.finish(quiet: .seconds(60), cap: .seconds(2))
        let elapsed = ContinuousClock.now - started

        chatter.cancel()
        await chatter.value

        XCTAssertFalse(output.stdout.isEmpty)
        XCTAssertGreaterThanOrEqual(elapsed, .seconds(2))
        XCTAssertLessThan(elapsed, .seconds(30), "the cap, not the 60 s quiet window, must end it")
        withExtendedLifetime(stdout) {}
        withExtendedLifetime(stderr) {}
    }
}
