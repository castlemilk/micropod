import Foundation
import MicropodCore
import MicropodRuntime
import SwiftProtobuf

/// RigService's standalone Rig Drain RPCs (`GetRigDrain`, `DrainRig`,
/// `ReleaseRigDrain`) and their `/v1/rig/drain` REST twins.
extension APIHandlers {
    private static func drainRFC3339(_ date: Date) -> String {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        return formatter.string(from: date)
    }

    static func rigDrainProto(_ status: HVFMachineDrainStatus) -> Micropod_V1_RigDrainStatus {
        .with {
            $0.draining = status.draining
            $0.drained = status.drained
            if let reason = status.reason { $0.reason = reason }
            if let op = status.operationID { $0.operationID = op }
            if let started = status.startedAt { $0.startedAt = drainRFC3339(started) }
            if let expires = status.expiresAt { $0.expiresAt = drainRFC3339(expires) }
            $0.activeContainers = Int32(clamping: status.activeContainers)
            $0.activeSessions = Int32(clamping: status.activeSessions)
            $0.machineRunning = status.machineRunning
            $0.summary = status.summary
            if let error = status.probeError { $0.probeError = error }
            $0.activeImageOperations = Int32(clamping: status.activeImageOperations)
            $0.activeBuilds = Int32(clamping: status.activeBuilds)
        }
    }

    /// `GetRigDrain` and `GET /v1/rig/drain`.
    func rigDrainStatus() async -> Micropod_V1_RigDrainStatus {
        let client = hvfMachineClient()
        return Self.rigDrainProto(await HVFMachineDrain.status(layout: client.layout, client: client))
    }

    /// `DrainRig` and `POST /v1/rig/drain`.
    func drainRig(_ req: Micropod_V1_DrainRigRequest) async throws -> Micropod_V1_RigDrainStatus {
        let client = hvfMachineClient()
        let timeout: Duration = req.timeoutSeconds > 0 ? .seconds(Int64(req.timeoutSeconds)) : .zero
        let ttl: Duration = req.ttlSeconds > 0 ? .seconds(Int64(req.ttlSeconds)) : .zero
        do {
            let status = try await HVFMachineDrain.drain(
                layout: client.layout,
                reason: req.reason.isEmpty ? nil : req.reason,
                operationID: req.operationID.isEmpty ? nil : req.operationID,
                timeout: timeout,
                stopContainers: req.stopContainers,
                ttl: ttl,
                client: client)
            return Self.rigDrainProto(status)
        } catch {
            throw Self.connectError(error)
        }
    }

    /// `ReleaseRigDrain` and `DELETE /v1/rig/drain`.
    func releaseRigDrain() async throws -> Micropod_V1_RigDrainStatus {
        let client = hvfMachineClient()
        do {
            let status = try await HVFMachineDrain.release(layout: client.layout, client: client)
            return Self.rigDrainProto(status)
        } catch {
            throw Self.connectError(error)
        }
    }
}
