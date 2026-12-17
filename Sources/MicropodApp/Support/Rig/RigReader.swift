import Foundation
import MicropodCore
import MicropodRuntime
import SwiftProtobuf

/// Where the rig's facts come from. Reads only, except `prune` and
/// `setMachineResources`, which the controls send only for a preview the
/// operator confirmed.
protocol RigReading: Sendable {
    /// The engine's own listing (not the router's merged one).
    func containers() async throws -> [RigContainer]
    /// RigService `GetMachineCapacity` over the API socket.
    func capacity() async throws -> Micropod_V1_MachineCapacity
    /// RigService `GetHVFUpdateStatus` over the API socket.
    func updateStatus() async throws -> Micropod_V1_HVFUpdateStatus
    func caches() async throws -> RigCacheReport
    func metrics() async throws -> RigEngineMetrics
    func version() async throws -> RigEngineVersion
    func diskUsage() async throws -> RigDiskUsage
    func stats(id: String) async throws -> RigStatsSample
    /// state.json and the newest watchdog incident: local files.
    func machineRecord() async throws -> RigMachineRecord
    /// Whether the supervisor published `running` and the engine socket is
    /// there (no guest round trip).
    func engineReachable() async -> Bool

    func logs(id: String, tail: Int) async throws -> String
    func inspect(id: String) async throws -> Data
    /// CacheService `PruneCaches` over the API socket.
    func prune(_ request: Micropod_V1_PruneCachesRequest) async throws -> Micropod_V1_PruneCachesResponse
    /// One page of the local Cuttlefish agent's per-job cache history
    /// (`127.0.0.1:5555/cache/history`), the records after `after`.
    func cacheHistory(after: UInt64) async throws -> RigCacheHistoryPage
    /// The engine's resource series of every container, its families and
    /// the machine (`GET /micropod/stats/containers`): a watch route that
    /// answers from the engine's own store.
    func engineStats(_ query: Micropod_V1_EngineStatsQuery) async throws -> Micropod_V1_EngineContainerStatsList
    /// One container's series (`GET /micropod/stats/containers/{id}`).
    func engineContainerStats(id: String, _ query: Micropod_V1_EngineStatsQuery) async throws
        -> Micropod_V1_EngineContainerStatsReply
    /// RigService `GetMachineResources` over the API socket: the machine's
    /// size, what waits for a restart, what is in use and the bounds.
    func machineResources() async throws -> Micropod_V1_MachineResources
    /// RigService `SetMachineResources`: a dry run to preview a change, or
    /// the change the operator confirmed.
    func setMachineResources(_ request: Micropod_V1_SetMachineResourcesRequest) async throws
        -> Micropod_V1_SetMachineResourcesResult
    /// Live acceleration recommendations (`GET /micropod/recommendations`), a
    /// zero-walk watch route on engines that support it.
    func recommendations() async throws -> HVFRecommendationsReport
}

extension RigReading {
    /// An engine predating `/micropod/recommendations` has no live report;
    /// `RigRecommendations.derive` falls back cleanly to local signals.
    func recommendations() async throws -> HVFRecommendationsReport {
        throw MicropodError.message("unimplemented: acceleration recommendations route not available")
    }
    /// A reader with no agent beside it has no history.
    func cacheHistory(after: UInt64) async throws -> RigCacheHistoryPage {
        throw RigCacheHistoryError.unavailable("absent")
    }

    /// A reader without the routes: the monitor samples `docker stats`.
    func engineStats(_ query: Micropod_V1_EngineStatsQuery) async throws -> Micropod_V1_EngineContainerStatsList {
        throw RigEngineStatsError.unsupported("not read")
    }

    func engineContainerStats(id: String, _ query: Micropod_V1_EngineStatsQuery) async throws
        -> Micropod_V1_EngineContainerStatsReply
    {
        throw RigEngineStatsError.unsupported("not read")
    }

    /// A reader without RigService's sizing (an API that predates it).
    func machineResources() async throws -> Micropod_V1_MachineResources {
        throw LocalAPI.RemoteError(code: "unimplemented", message: "machine resources are not available")
    }

    func setMachineResources(_ request: Micropod_V1_SetMachineResourcesRequest) async throws
        -> Micropod_V1_SetMachineResourcesResult
    {
        throw LocalAPI.RemoteError(code: "unimplemented", message: "machine resources are not available")
    }
}

/// The rig's routes as this Mac serves them: the engine socket under the
/// machine's root, the API socket, and the machine's state files. Every
/// call has its own deadline, so a hung engine costs a timeout, never the
/// main thread.
struct LiveRigReader: RigReading {
    let layout: HVFMachineLayout
    let api: LocalAPI
    let docker: DockerClient

    init(
        layout: HVFMachineLayout = HVFMachineLayout(
            root: HVFMachineLayout.standardRoot(home: FileManager.default.homeDirectoryForCurrentUser)),
        api: LocalAPI = .live()
    ) {
        self.layout = layout
        self.api = api
        docker = DockerClient(endpoint: .unix(layout.dockerSocket.path), apiVersion: HVFMachineClient.apiVersion)
    }

    /// Per-route deadlines: the listing and counters answer from memory;
    /// the cache inventory walks sizes; `/system/df` walks volumes.
    enum Deadline {
        static let fast: Duration = .seconds(4)
        static let caches: Duration = .seconds(10)
        static let diskUsage: Duration = .seconds(25)
        static let api = 8
    }

    func containers() async throws -> [RigContainer] {
        try await getJSON("/containers/json", query: ["all": "1"], deadline: Deadline.fast) {
            try JSONDecoder().decode([RigContainer].self, from: $0)
        }
    }

    func capacity() async throws -> Micropod_V1_MachineCapacity {
        try await withDeadline(.seconds(Deadline.api + 1)) {
            try await api.unary(
                "RigService", "GetMachineCapacity", Micropod_V1_Empty(), as: Micropod_V1_MachineCapacity.self,
                timeout: Deadline.api)
        }
    }

    func updateStatus() async throws -> Micropod_V1_HVFUpdateStatus {
        try await withDeadline(.seconds(Deadline.api + 1)) {
            try await api.unary(
                "RigService", "GetHVFUpdateStatus", Micropod_V1_Empty(), as: Micropod_V1_HVFUpdateStatus.self,
                timeout: Deadline.api)
        }
    }

    func caches() async throws -> RigCacheReport {
        try await getJSON("/micropod/caches", deadline: Deadline.caches) { try RigCacheReport.decode($0) }
    }

    func metrics() async throws -> RigEngineMetrics {
        try await getJSON("/micropod/metrics", deadline: Deadline.fast) { try RigEngineMetrics.decode($0) }
    }

    func recommendations() async throws -> HVFRecommendationsReport {
        try await getJSON("/micropod/recommendations", deadline: Deadline.fast) {
            try JSONDecoder().decode(HVFRecommendationsReport.self, from: $0)
        }
    }

    func version() async throws -> RigEngineVersion {
        try await getJSON("/version", deadline: Deadline.fast) {
            try JSONDecoder().decode(RigEngineVersion.self, from: $0)
        }
    }

    func diskUsage() async throws -> RigDiskUsage {
        try await getJSON("/system/df", deadline: Deadline.diskUsage) {
            try JSONDecoder().decode(RigDiskUsage.self, from: $0)
        }
    }

    func stats(id: String) async throws -> RigStatsSample {
        guard RigContainerReference.isValid(id) else { throw MicropodError.message("invalidArgument: container id") }
        return try await getJSON("/containers/\(id)/stats", query: ["stream": "false"], deadline: Deadline.fast) {
            try RigStatsSample.decode($0)
        }
    }

    func machineRecord() async throws -> RigMachineRecord {
        let layout = layout
        return try await Task.detached(priority: .utility) {
            let state = try HVFMachineState.load(from: layout.state)
            let tail = Self.tail(of: layout.incidentsLog, bytes: 16 << 10)
            return RigMachineRecord(state: state, lastIncident: tail.flatMap { RigWatchdogIncident.last(in: $0) })
        }.value
    }

    func engineReachable() async -> Bool {
        let layout = layout
        return await Task.detached(priority: .utility) {
            guard FileManager.default.fileExists(atPath: layout.dockerSocket.path),
                let state = try? HVFMachineState.load(from: layout.state)
            else { return false }
            return state.phase == .running
        }.value
    }

    func logs(id: String, tail: Int) async throws -> String {
        guard RigContainerReference.isValid(id) else { throw MicropodError.message("invalidArgument: container id") }
        let query = ["stdout": "1", "stderr": "1", "tail": "\(max(1, min(tail, 5000)))", "timestamps": "1"]
        return try await getJSON("/containers/\(id)/logs", query: query, deadline: .seconds(10)) { body in
            let streams = DockerClient.demux(body)
            // A TTY container's logs are not multiplexed: demux finds nothing.
            if streams.stdout.isEmpty, streams.stderr.isEmpty, !body.isEmpty {
                return String(decoding: body, as: UTF8.self)
            }
            return String(decoding: streams.stdout, as: UTF8.self) + String(decoding: streams.stderr, as: UTF8.self)
        }
    }

    func inspect(id: String) async throws -> Data {
        guard RigContainerReference.isValid(id) else { throw MicropodError.message("invalidArgument: container id") }
        return try await getJSON("/containers/\(id)/json", deadline: Deadline.fast) { $0 }
    }

    func prune(_ request: Micropod_V1_PruneCachesRequest) async throws -> Micropod_V1_PruneCachesResponse {
        // A prune replies when it is done; the engine waits up to 10 s for
        // a running janitor first.
        try await api.unary(
            "CacheService", "PruneCaches", request, as: Micropod_V1_PruneCachesResponse.self, timeout: 120)
    }

    func cacheHistory(after: UInt64) async throws -> RigCacheHistoryPage {
        try await RigCacheHistoryReader.page(after: after)
    }

    func machineResources() async throws -> Micropod_V1_MachineResources {
        try await withDeadline(.seconds(Deadline.api + 1)) {
            try await api.unary(
                "RigService", "GetMachineResources", Micropod_V1_Empty(), as: Micropod_V1_MachineResources.self,
                timeout: Deadline.api)
        }
    }

    /// A dry run answers at once; a change writes files; with `restart` the
    /// machine restarts, its disks grown first (minutes for a large disk).
    func setMachineResources(_ request: Micropod_V1_SetMachineResourcesRequest) async throws
        -> Micropod_V1_SetMachineResourcesResult
    {
        try await api.unary(
            "RigService", "SetMachineResources", request, as: Micropod_V1_SetMachineResourcesResult.self,
            timeout: request.restart ? 900 : 30)
    }

    func engineStats(_ query: Micropod_V1_EngineStatsQuery) async throws -> Micropod_V1_EngineContainerStatsList {
        try await stats("/micropod/stats/containers", query)
    }

    func engineContainerStats(id: String, _ query: Micropod_V1_EngineStatsQuery) async throws
        -> Micropod_V1_EngineContainerStatsReply
    {
        guard RigContainerReference.isValid(id) else { throw MicropodError.message("invalidArgument: container id") }
        return try await stats("/micropod/stats/containers/\(id)", query)
    }

    /// A stats route: decoded as the host API decodes it (null is unset, or
    /// NaN in a series; another schema version is refused), with the
    /// status mapped to why there is no answer.
    private func stats<M: SwiftProtobuf.Message>(_ path: String, _ query: Micropod_V1_EngineStatsQuery)
        async throws -> M
    {
        let docker = docker
        guard docker.reachable else {
            throw MicropodError.message(
                "unavailable: the machine's engine socket is not there (\(layout.dockerSocket.lastPathComponent))")
        }
        let parameters = RigResourceQuery.parameters(query)
        let response = try await withDeadline(Deadline.fast) {
            try await docker.request("GET", path, query: parameters, timeout: Deadline.fast)
        }
        guard response.status == 200 else {
            let message =
                ((try? JSONSerialization.jsonObject(with: response.body)) as? [String: Any])?["message"] as? String
                ?? String(decoding: response.body.prefix(512), as: UTF8.self)
            throw RigEngineStatsError.from(status: response.status, message: message)
        }
        let body = response.body
        return try await Task.detached(priority: .utility) {
            try HVFMachineClient.decodeEngineStats(body, as: M.self)
        }.value
    }

    // MARK: Plumbing

    private func getJSON<T: Sendable>(
        _ path: String, query: [String: String] = [:], deadline: Duration,
        decode: @escaping @Sendable (Data) throws -> T
    ) async throws -> T {
        let docker = docker
        guard docker.reachable else {
            throw MicropodError.message(
                "unavailable: the machine's engine socket is not there (\(layout.dockerSocket.lastPathComponent))")
        }
        let response = try await withDeadline(deadline) {
            try await docker.request("GET", path, query: query, timeout: deadline)
        }
        guard (200..<300).contains(response.status) else {
            let message =
                ((try? JSONSerialization.jsonObject(with: response.body)) as? [String: Any])?["message"] as? String
            throw MicropodError.message(
                "the engine answered HTTP \(response.status) for \(path)\(message.map { ": \($0)" } ?? "")")
        }
        return try decode(response.body)
    }

    static func tail(of url: URL, bytes: Int) -> Data? {
        guard let handle = try? FileHandle(forReadingFrom: url) else { return nil }
        defer { try? handle.close() }
        guard let size = try? handle.seekToEnd() else { return nil }
        try? handle.seek(toOffset: size > UInt64(bytes) ? size - UInt64(bytes) : 0)
        return try? handle.readToEnd()
    }
}

struct RigDeadlineExceeded: Error, LocalizedError {
    let seconds: Int64
    var errorDescription: String? { "no answer within \(seconds) s" }
}

/// `operation`, or `RigDeadlineExceeded` once `deadline` passes; the
/// operation is cancelled then (the Docker client closes its socket).
func withDeadline<T: Sendable>(_ deadline: Duration, _ operation: @escaping @Sendable () async throws -> T)
    async throws -> T
{
    try await withThrowingTaskGroup(of: T.self) { group in
        group.addTask { try await operation() }
        group.addTask {
            try await Task.sleep(for: deadline)
            throw RigDeadlineExceeded(seconds: deadline.components.seconds)
        }
        defer { group.cancelAll() }
        guard let first = try await group.next() else { throw CancellationError() }
        return first
    }
}
