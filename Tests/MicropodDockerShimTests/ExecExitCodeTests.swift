import XCTest

@testable import MicropodDockerShim

/// Docker-conventional exec exit codes: the Apple CLI reports failed exec
/// spawns as plain failures, so the shim recovers 126/127 from stderr text.
final class ExecExitCodeTests: XCTestCase {
    func testZeroPassesThrough() {
        XCTAssertEqual(ExecSession.dockerExitCode(cliStatus: 0, stderr: ""), 0)
        XCTAssertEqual(
            ExecSession.dockerExitCode(cliStatus: 0, stderr: "failed to find target executable /x"), 0)
    }

    func testMissingBinaryMapsTo127() {
        let stderr =
            "Error: failed to start process abc (cause: \"internalError: \"startProcess: failed to start process: internalError: \"vmexec error: internalError: \"failed to find target executable /bin/sh\"\"\"\")"
        XCTAssertEqual(ExecSession.dockerExitCode(cliStatus: 1, stderr: stderr), 127)
    }

    func testPermissionDeniedMapsTo126() {
        let stderr =
            "Error: failed to exec [/etc/hostname] Error Domain=NSPOSIXErrorDomain Code=13 \"Permission denied\"\nError: failed to start process abc (cause: ...)"
        XCTAssertEqual(ExecSession.dockerExitCode(cliStatus: 1, stderr: stderr), 126)
    }

    func testGenuineExitsPassThrough() {
        for code: Int32 in [1, 2, 7, 42, 125, 137, 143] {
            XCTAssertEqual(
                ExecSession.dockerExitCode(cliStatus: code, stderr: "some output\n"),
                Int(code), "exit \(code) must survive")
            XCTAssertEqual(
                ExecSession.dockerExitCode(cliStatus: code, stderr: ""), Int(code))
        }
    }

    func testStartFailureWithoutMarkerPassesThrough() {
        // Unknown failure text: report what the runtime said, don't invent 127.
        XCTAssertEqual(
            ExecSession.dockerExitCode(cliStatus: 3, stderr: "weird failure"), 3)
    }

    func testExecCreateDecodesDockerUserStringAndRejectsMalformedPayloads() throws {
        let standardJSON = Data(
            #"{"Cmd":["id"],"User":"1000:1000","WorkingDir":"/work","Env":["FOO=bar"],"AttachStdin":true,"Tty":true,"Privileged":true}"#
                .utf8)
        let parsed = try JSONDecoder().decode(DockerExecCreate.self, from: standardJSON)
        XCTAssertEqual(parsed.User, "1000:1000")
        XCTAssertEqual(parsed.WorkingDir, "/work")
        XCTAssertEqual(parsed.Env, ["FOO=bar"])
        XCTAssertEqual(parsed.AttachStdin, true)
        XCTAssertEqual(parsed.Tty, true)
        XCTAssertEqual(parsed.Privileged, true)

        let legacyJSON = Data(#"{"Cmd":["id"],"User":{"username":"alice","mode":"0755"}}"#.utf8)
        let legacy = try JSONDecoder().decode(DockerExecCreate.self, from: legacyJSON)
        XCTAssertEqual(legacy.User, "0755:alice")

        // Malformed User type and NUL byte must fail visibly rather than silently dropping.
        XCTAssertThrowsError(
            try JSONDecoder().decode(
                DockerExecCreate.self, from: Data(#"{"Cmd":["id"],"User":12345}"#.utf8)))
        XCTAssertThrowsError(
            try JSONDecoder().decode(
                DockerExecCreate.self, from: Data(#"{"Cmd":["id"],"User":"root\u0000bad"}"#.utf8)))
        XCTAssertThrowsError(
            try JSONDecoder().decode(
                DockerExecCreate.self, from: Data(#"{"Cmd":["id"],"Tty":"yes"}"#.utf8)))
    }

    func testExecBodyForwardsCreateTimeOptions() {
        let record = ShimState.ExecRecord(
            id: "exec-1", containerID: "ctr-1", cmd: ["sh", "-c", "id"],
            user: "1000:1000", workingDir: "/app", env: ["A=1", "B=2"],
            attachStdin: true, attachStdout: true, attachStderr: false,
            tty: true, privileged: true, detachKeys: "ctrl-p,ctrl-q",
            running: false, exitCode: nil)
        let body = Router.execBody(for: record, tty: nil)
        XCTAssertEqual(body.Cmd, ["sh", "-c", "id"])
        XCTAssertEqual(body.User, "1000:1000")
        XCTAssertEqual(body.WorkingDir, "/app")
        XCTAssertEqual(body.Env, ["A=1", "B=2"])
        XCTAssertEqual(body.AttachStdin, true)
        XCTAssertEqual(body.AttachStdout, true)
        XCTAssertEqual(body.AttachStderr, false)
        XCTAssertEqual(body.Tty, true)
        XCTAssertEqual(body.Privileged, true)
        XCTAssertEqual(body.DetachKeys, "ctrl-p,ctrl-q")

        // Explicit start-time Tty override wins over create-time default.
        let overrideTty = Router.execBody(for: record, tty: false)
        XCTAssertEqual(overrideTty.Tty, false)
    }

    func testNormalizeKillSignalAcceptsNamedAndNumericAndRejectsInvalid() throws {
        XCTAssertEqual(try Router.normalizeKillSignal(""), "KILL")
        XCTAssertEqual(try Router.normalizeKillSignal("SIGTERM"), "TERM")
        XCTAssertEqual(try Router.normalizeKillSignal("term"), "TERM")
        XCTAssertEqual(try Router.normalizeKillSignal("sigusr1"), "USR1")
        XCTAssertEqual(try Router.normalizeKillSignal("INT"), "INT")
        XCTAssertEqual(try Router.normalizeKillSignal("15"), "15")
        XCTAssertEqual(try Router.normalizeKillSignal("9"), "9")

        XCTAssertThrowsError(try Router.normalizeKillSignal("0"))
        XCTAssertThrowsError(try Router.normalizeKillSignal("-9"))
        XCTAssertThrowsError(try Router.normalizeKillSignal("99"))
        XCTAssertThrowsError(try Router.normalizeKillSignal("NOTASIGNAL"))
        XCTAssertThrowsError(try Router.normalizeKillSignal("TERM;rm"))
    }
}
