import Foundation
import MicropodCore
import MicropodRuntime

/// RigService's rig profile (`GetMachineProfile`, `ApplyMachineProfile`) and
/// their `/v1/rig/profile` REST twins (HVFMachineProfile).
extension APIHandlers {
    static let machineProfileOwnerOnly =
        "machine profile: a profile is applied only on the owner's private API socket (or with `micropod machine "
        + "profile apply`): its host ports and host reach expose this Mac; nothing was written"

    /// The machine's profile as machine.json holds it and the running
    /// machine does it, `spec` as desired.
    private func machineProfileReport(
        _ client: HVFMachineClient, spec: HVFMachineProfile.Spec = .init()
    ) throws -> HVFMachineProfile.Report {
        let config: HVFMachineConfig
        do {
            config = try HVFMachineConfig.load(from: client.layout.config)
        } catch {
            throw ConnectDecodeError(
                code: .failedPrecondition, message: "machine profile: machine.json does not read: \(error)")
        }
        return HVFMachineProfile.report(layout: client.layout, config: config, status: client.status(), spec: spec)
    }

    /// `GetMachineProfile` and `GET /v1/rig/profile`.
    func machineProfile() throws -> Micropod_V1_MachineProfile {
        try machineProfileReport(hvfMachineClient()).message
    }

    /// `ApplyMachineProfile` and `POST /v1/rig/profile`: the owner's socket
    /// only.
    func applyMachineProfile(_ req: Micropod_V1_ApplyMachineProfileRequest) async throws -> Micropod_V1_MachineProfile {
        guard RequestOrigin.ownerSocket else {
            throw ConnectDecodeError(code: .permissionDenied, message: Self.machineProfileOwnerOnly)
        }
        let spec = HVFMachineProfile.Spec(req.profile)
        guard !spec.isEmpty || req.restartIfNeeded else {
            throw ConnectDecodeError(
                code: .invalidArgument,
                message: "machine profile: name a setting (image_names, required_host_ports, host_reach, "
                    + "docker_socket) or restart_if_needed; nothing was written")
        }
        let client = hvfMachineClient()
        do {
            var report = try HVFMachineProfile.apply(spec, layout: client.layout, status: { client.status() })
            if req.restartIfNeeded {
                let applied = report
                report = try await HVFMachineProfile.restartIfNeeded(
                    report, ifIdle: req.ifIdle,
                    busy: { await HVFMachineProfile.busy(layout: client.layout, client: client, hook: nil) },
                    restart: { try await client.restart() },
                    reread: { (try? self.machineProfileReport(client, spec: spec)) ?? applied })
            }
            return report.message
        } catch let error as ConnectDecodeError {
            throw error
        } catch {
            throw Self.connectError(error)
        }
    }
}
