import Foundation
import MicropodCore
import MicropodRuntime

/// RigService's rig profile (`GetMachineProfile`, `ApplyMachineProfile`) and
/// their `/v1/rig/profile` REST twins (HVFMachineProfile). Both on the
/// owner's private API socket only: the profile says what this Mac exposes
/// to its containers, and applying it can loosen that.
extension APIHandlers {
    static let machineProfileOwnerOnly =
        "machine profile: read and applied only on the owner's private API socket (or with `micropod machine "
        + "profile`): it says what this Mac exposes to its containers; nothing was read or written"

    private static func requireOwnerSocketForProfile() throws {
        guard RequestOrigin.ownerSocket else {
            throw ConnectDecodeError(code: .permissionDenied, message: machineProfileOwnerOnly)
        }
    }

    /// The machine's profile as machine.json holds it, and as the running
    /// machine does it (its engine's policy), `spec` as desired.
    private func machineProfileReport(
        _ client: HVFMachineClient, spec: HVFMachineProfile.Spec = .init()
    ) async throws -> HVFMachineProfile.Report {
        let config: HVFMachineConfig
        do {
            config = try HVFMachineConfig.load(from: client.layout.config)
        } catch {
            throw ConnectDecodeError(
                code: .failedPrecondition, message: "machine profile: machine.json does not read: \(error)")
        }
        return HVFMachineProfile.report(
            layout: client.layout, config: config, status: client.status(), spec: spec,
            enginePolicy: await HVFMachineProfile.enginePolicy(client: client))
    }

    /// `GetMachineProfile` and `GET /v1/rig/profile`.
    func machineProfile() async throws -> Micropod_V1_MachineProfile {
        try Self.requireOwnerSocketForProfile()
        return try await machineProfileReport(hvfMachineClient()).message
    }

    /// `ApplyMachineProfile` and `POST /v1/rig/profile`.
    func applyMachineProfile(_ req: Micropod_V1_ApplyMachineProfileRequest) async throws -> Micropod_V1_MachineProfile {
        try Self.requireOwnerSocketForProfile()
        let client = hvfMachineClient()
        do {
            let spec = try HVFMachineProfile.Spec(req.profile)
            guard !spec.isEmpty || req.restartIfNeeded else {
                throw ConnectDecodeError(
                    code: .invalidArgument,
                    message: "machine profile: name a setting (image_names, required_host_ports, host_reach, "
                        + "docker_socket) or restart_if_needed; nothing was written")
            }
            let report = try await HVFMachineProfile.apply(
                spec, layout: client.layout, status: { client.status() }, origin: "the owner's API socket",
                ifIdle: req.ifIdle, restartIfNeeded: req.restartIfNeeded, admission: .drain(client: client),
                enginePolicy: { await HVFMachineProfile.enginePolicy(client: client) },
                restart: { try await client.restart() },
                reread: {
                    (try? await self.machineProfileReport(client, spec: spec))
                        ?? HVFMachineProfile.report(
                            layout: client.layout, config: HVFMachineConfig(), status: client.status(), spec: spec)
                })
            return report.message
        } catch let error as ConnectDecodeError {
            throw error
        } catch {
            throw Self.connectError(error)
        }
    }
}
