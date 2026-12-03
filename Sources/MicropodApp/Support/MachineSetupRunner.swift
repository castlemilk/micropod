import Foundation
import MicropodCore
import MicropodRuntime

/// "Set up Micropod engine" as the app runs it: the same setup a person runs
/// in Terminal (`micropod setup --autostart --docker --use`), from the CLI
/// in this app's bundle, read as `--events` lines. The steps, the disk
/// image download when the bundled disk cannot be unpacked, and what setup
/// leaves selected stay in one place, the CLI. Setup runs as this account:
/// no administrator password.
protocol MachineSetupRunning: Sendable {
    /// Every event setup reports, in order, ending with its `result`.
    /// Finishes by throwing only when setup could not run or report at all.
    func events() -> AsyncThrowingStream<HVFSetupEvent, Error>
}

struct CLIMachineSetup: MachineSetupRunning {
    /// What the app passes. `--allow-download` lets setup fetch the engine's
    /// disk image when this Mac cannot unpack the bundled one (no zstd).
    static let arguments = [
        "setup", "--autostart", "--docker", "--use", HVFMachineBootstrap.allowDownloadFlag, "--events",
    ]
    /// The same setup typed in Terminal.
    static let command = "micropod setup --autostart --docker --use"

    var executable: URL
    var environment: [String: String]

    /// The CLI inside this app (Contents/MacOS/micropod-cli), else the one
    /// the app links at `~/.local/bin/micropod`.
    static func live(
        bundle: URL = Bundle.main.bundleURL, binDirectory: URL = CLIInstall.binDirectory,
        environment base: [String: String] = ProcessInfo.processInfo.environment
    ) -> CLIMachineSetup {
        let bundled = bundle.appendingPathComponent("Contents/MacOS/micropod-cli")
        let executable =
            FileManager.default.isExecutableFile(atPath: bundled.path)
            ? bundled : binDirectory.appendingPathComponent("micropod")
        var environment = base
        environment["MICROPOD_NO_UPDATE_NOTIFIER"] = "1"
        environment["NO_COLOR"] = "1"
        return CLIMachineSetup(executable: executable, environment: environment)
    }

    func events() -> AsyncThrowingStream<HVFSetupEvent, Error> {
        let executable = executable
        let environment = environment
        return AsyncThrowingStream { continuation in
            let task = Task.detached(priority: .userInitiated) {
                do {
                    try await Self.run(executable: executable, environment: environment) { continuation.yield($0) }
                    continuation.finish()
                } catch {
                    continuation.finish(throwing: error)
                }
            }
            continuation.onTermination = { _ in task.cancel() }
        }
    }

    private static func run(
        executable: URL, environment: [String: String], yield: @Sendable (HVFSetupEvent) -> Void
    ) async throws {
        guard FileManager.default.isExecutableFile(atPath: executable.path) else {
            throw MicropodError.message(
                "The Micropod CLI is not at \(executable.path). Reinstall Micropod.app, then set up again.")
        }
        let process = Process()
        process.executableURL = executable
        process.arguments = arguments
        process.environment = environment
        let stdout = Pipe()
        let stderr = Pipe()
        process.standardOutput = stdout
        process.standardError = stderr
        process.standardInput = FileHandle.nullDevice
        let exited = AsyncStream<Int32> { continuation in
            process.terminationHandler = { finished in
                continuation.yield(finished.terminationStatus)
                continuation.finish()
            }
        }
        try process.run()
        let errors = Task.detached { stderr.fileHandleForReading.readDataToEndOfFile() }
        var result = false
        for try await line in stdout.fileHandleForReading.bytes.lines {
            guard let event = HVFSetupEvent.parse(Substring(line)) else { continue }
            result = result || event.kind == .result
            yield(event)
        }
        var status: Int32 = -1
        for await code in exited { status = code }
        let text = String(decoding: await errors.value, as: UTF8.self)
        guard !result else { return }
        // No result line: setup died before it could report (a crash, a
        // CLI too old for --events). Its last error line says why.
        let last = text.split(separator: "\n").last.map { String($0).trimmingCharacters(in: .whitespaces) }
        throw MicropodError.message(
            last.map { $0.hasPrefix("error: ") ? String($0.dropFirst(7)) : $0 }
                ?? "setup exited with status \(status) before it reported a result")
    }
}
