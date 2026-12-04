import Darwin
import Foundation
import MicropodCore

/// `micropod runtime update`: brings the dedicated runtime (setup app, root
/// helper, dedicated API, Apple build) to the release the installed desktop
/// app carries. The root helper verifies and installs it; this command only
/// asks and follows. See docs/runtime-component-update.md.
enum RuntimeUpdateCommands {
    static let usage = """
        usage: micropod runtime update [--rollback] [--detach] [--json]
               micropod runtime update --bootstrap      how to install the root-owned runtime authority (once)
        """

    /// What `runtime update` says on a Mac without the dedicated runtime:
    /// there is nothing to update, and nothing to install first.
    static let nothingToUpdate =
        "Nothing to update: Micropod's dedicated Apple runtime is not set up on this Mac, and the Micropod engine "
        + "updates with the app (`micropod update`). install-authority is not needed here."

    static func run(
        _ args: [String],
        need: @Sendable () -> DedicatedRuntimeNeed = { DedicatedRuntimeNeed.current(owner: getuid()) }
    ) async throws {
        let parsed = try parseArgs(
            args, boolFlags: ["--rollback", "--detach", "--bootstrap"], valueFlags: [], commandName: "runtime update")
        guard !parsed.has("--help") else {
            print(usage)
            return
        }
        guard parsed.positionals.isEmpty else { throw UsageError(message: usage) }
        // Nothing is asked of the root helper of a runtime this Mac never
        // set up: an engine-only Mac is done, not failed. One set up but
        // unused is still updated when asked, and told it is optional.
        let need = need()
        guard need != .absent else {
            print(parsed.has("--bootstrap") ? DedicatedRuntimeUse.notNeeded : nothingToUpdate)
            return
        }
        if need == .unused, !MicropodCLI.jsonOutput {
            FileHandle.standardError.write(Data(("note: " + DedicatedRuntimeUse.optionalHere + "\n").utf8))
        }
        if parsed.has("--bootstrap") {
            try await bootstrap()
            return
        }
        let client = RuntimeComponentUpdateClient(log: { line in
            if !MicropodCLI.jsonOutput { print(line) }
        })
        let operation: UUID
        do {
            operation = try await client.request(rollback: parsed.has("--rollback"))
        } catch let legacy as RuntimeComponentUpdateClient.LegacyHelper {
            throw MicropodError.message(legacy.localizedDescription)
        }
        if !MicropodCLI.jsonOutput {
            print("Runtime component \(parsed.has("--rollback") ? "rollback" : "update") \(operation.uuidString)")
        }
        if parsed.has("--detach") { return }
        let summary = try await client.follow(operation)
        if MicropodCLI.jsonOutput {
            print(String(decoding: try JSONEncoder().encode(summary), as: UTF8.self))
        } else {
            print(summary.reason ?? summary.phase)
        }
        guard summary.phase == (summary.rollback ? "rolledBack" : "completed") else {
            throw MicropodError.message("Runtime component update ended \(summary.phase)")
        }
    }

    /// Chained by a rig upgrade once the new app is verified: asks the root
    /// helper to follow the app. Never throws; a helper too old for this is
    /// reported, not fatal, because the app upgrade itself completed.
    static func chain(follow: Bool, log: @escaping @Sendable (String) -> Void) async -> Bool {
        let client = RuntimeComponentUpdateClient(log: log)
        do {
            let operation = try await client.request(rollback: false)
            log("runtime component update \(operation.uuidString) requested")
            guard follow else { return true }
            let summary = try await client.follow(operation)
            log("runtime component update \(summary.phase): \(summary.reason ?? "")")
            return summary.phase == "completed"
        } catch let legacy as RuntimeComponentUpdateClient.LegacyHelper {
            // The app upgrade itself completed; the runtime needs a one-time
            // bootstrap, which is not a failure of this command.
            log("runtime components were not updated: \(legacy.localizedDescription)")
            return true
        } catch {
            log("runtime components were not updated: \(errorMessage(error))")
            return false
        }
    }

    // MARK: Bootstrap

    /// Runtime helpers before the root-owned authority ran from the setup
    /// app in /Applications, which any admin-group process can replace. Moving
    /// to the authority needs an administrator once; this command only says how.
    static func bootstrap() async throws {
        let status = try? await IsolatedRuntimeClient().call(.init(action: .status))
        if let protection = status?.componentProtection, protection == "protected" {
            print("The root-owned runtime authority is installed and protected: run `micropod runtime update`.")
            return
        }
        if let protection = status?.componentProtection {
            print("The runtime helper reports: \(protection).")
        }
        print(RuntimeAuthorityCommands.guidance(app: nil))
        print(
            """

            install-authority waits for the current helper to be idle, retires the legacy helper job itself
            (bootout, disable, an immutable bundle), finishes only once the authority serves, and can be run
            again after any interruption. Afterwards, as yourself:
              micropod runtime update        restart the dedicated runtime onto the new helper and API
            """)
    }
}
