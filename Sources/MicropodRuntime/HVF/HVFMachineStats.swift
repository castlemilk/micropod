import Foundation
import MicropodCore
import SwiftProtobuf

/// The guest engine's resource series as RigService's stats calls report
/// them (proto/micropod/v1/stats.proto): one `GET /micropod/stats/…` to the
/// guest engine, whose answer decodes into the typed messages as it is (the
/// messages' field names are the engine's JSON keys). The contract is
/// docs/shared-engine-rig.md "Resource series".
extension HVFMachineClient {
    /// Why a stats call has no answer.
    public struct StatsUnavailable: Error, Sendable, Equatable {
        public enum Code: String, Sendable {
            /// The machine does not serve, the engine did not answer, or it
            /// predates the routes, or its sampler is off.
            case unavailable
            /// No container by that ID, name or prefix (GetEngineContainerStats).
            case notFound
            /// The engine refused the query (an unknown field, a window
            /// longer than a day, an ambiguous prefix).
            case invalidArgument
        }
        public let code: Code
        public let message: String
    }

    /// The schema the decoder reads: an answer of another major version is
    /// refused rather than read wrongly.
    public static let engineStatsSchema = "micropod.stats.v1"

    public func listEngineContainerStats(
        _ query: Micropod_V1_EngineStatsQuery = .init(), timeout: Duration = .seconds(5)
    ) async throws -> Micropod_V1_EngineContainerStatsList {
        try await engineStats("/micropod/stats/containers", query, timeout: timeout)
    }

    public func engineContainerStats(
        id: String, _ query: Micropod_V1_EngineStatsQuery = .init(), timeout: Duration = .seconds(5)
    ) async throws -> Micropod_V1_EngineContainerStatsReply {
        guard Self.validContainerKey(id) else {
            throw StatsUnavailable(code: .invalidArgument, message: "'\(id)' is not a container ID, name or prefix")
        }
        return try await engineStats("/micropod/stats/containers/\(id)", query, timeout: timeout)
    }

    public func engineFamilyStats(
        _ query: Micropod_V1_EngineStatsQuery = .init(), timeout: Duration = .seconds(5)
    ) async throws -> Micropod_V1_EngineFamilyStatsList {
        try await engineStats("/micropod/stats/families", query, timeout: timeout)
    }

    public func engineMachineStats(
        _ query: Micropod_V1_EngineStatsQuery = .init(), timeout: Duration = .seconds(5)
    ) async throws -> Micropod_V1_EngineMachineStatsReply {
        try await engineStats("/micropod/stats/machine", query, timeout: timeout)
    }

    /// A Docker container name or ID (prefix): what the guest route takes
    /// as one path segment.
    static func validContainerKey(_ key: String) -> Bool {
        guard let first = key.unicodeScalars.first, key.count <= 255,
            CharacterSet.alphanumerics.contains(first)
        else { return false }
        let allowed = CharacterSet(charactersIn: "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-")
        return key.unicodeScalars.allSatisfy { allowed.contains($0) }
    }

    /// The guest route's query parameters for `query`.
    static func engineStatsParameters(_ query: Micropod_V1_EngineStatsQuery) -> [String: String] {
        var out: [String: String] = [:]
        if query.sinceSeconds > 0 { out["since"] = String(query.sinceSeconds) }
        if query.afterUnixMs > 0 { out["after"] = String(query.afterUnixMs) }
        if query.stepSeconds > 0 { out["step"] = String(query.stepSeconds) }
        if !query.fields.isEmpty { out["fields"] = query.fields.joined(separator: ",") }
        if !query.machineFields.isEmpty { out["machine_fields"] = query.machineFields.joined(separator: ",") }
        if !query.state.isEmpty { out["state"] = query.state }
        if !query.family.isEmpty { out["family"] = query.family }
        if !query.labels.isEmpty { out["labels"] = query.labels }
        return out
    }

    func engineStats<M: SwiftProtobuf.Message>(
        _ path: String, _ query: Micropod_V1_EngineStatsQuery, timeout: Duration
    ) async throws -> M {
        guard isServing else {
            throw StatsUnavailable(
                code: .unavailable, message: "the hvf machine is not serving (see `micropod machine status`)")
        }
        let response: DockerClient.Response
        do {
            response = try await docker.request(
                "GET", path, query: Self.engineStatsParameters(query), timeout: timeout)
        } catch {
            throw StatsUnavailable(
                code: .unavailable, message: "the guest engine did not answer: \(error.localizedDescription)")
        }
        switch response.status {
        case 200:
            break
        case 501:
            throw StatsUnavailable(
                code: .unavailable,
                message: "the machine's engine does not keep resource series (update the machine's payload)")
        case 404 where path.hasPrefix("/micropod/stats/containers/"):
            throw StatsUnavailable(code: .notFound, message: response.message)
        case 400, 409:
            throw StatsUnavailable(code: .invalidArgument, message: response.message)
        default:
            throw StatsUnavailable(
                code: .unavailable, message: "the guest engine answered HTTP \(response.status): \(response.message)")
        }
        do {
            return try Self.decodeEngineStats(response.body)
        } catch let error as StatsUnavailable {
            throw error
        } catch {
            throw StatsUnavailable(
                code: .unavailable, message: "the guest engine's stats could not be read: \(error)")
        }
    }

    /// Decodes a guest stats answer. The engine writes null for a value it
    /// does not have: for a singular field that is proto JSON's own unset,
    /// and in a series column it becomes NaN, which proto JSON spells "NaN".
    /// Fields this build does not know are skipped (the schema only adds).
    ///
    /// Fast path: scans the UTF-8 JSON linearly in a single pass, rewriting
    /// `null` literals inside JSON arrays (`[...]`) to `"NaN"` without building
    /// an intermediate `JSONSerialization` object graph (zero copy when no array
    /// `null` is present), then decodes directly into `SwiftProtobuf`.
    public static func decodeEngineStats<M: SwiftProtobuf.Message>(_ body: Data, as _: M.Type = M.self) throws -> M {
        guard Self.firstNonWhitespaceByte(in: body) == UInt8(ascii: "{") else {
            throw StatsUnavailable(code: .unavailable, message: "the answer is not a JSON object")
        }
        let normalized = Self.replaceNullInJSONArrays(body) ?? body
        var options = JSONDecodingOptions()
        options.ignoreUnknownFields = true
        do {
            let decoded = try M(jsonUTF8Data: normalized, options: options)
            if let schemaMsg = decoded as? any EngineStatsSchemaMessage,
                !schemaMsg.schema.isEmpty, schemaMsg.schema != engineStatsSchema
            {
                throw StatsUnavailable(
                    code: .unavailable,
                    message:
                        "the guest engine answers stats schema \(schemaMsg.schema); this build reads \(engineStatsSchema)"
                )
            }
            return decoded
        } catch let error as StatsUnavailable {
            throw error
        } catch {
            if let object = (try? JSONSerialization.jsonObject(with: body)) as? [String: Any],
                let schema = object["schema"] as? String, schema != engineStatsSchema
            {
                throw StatsUnavailable(
                    code: .unavailable,
                    message: "the guest engine answers stats schema \(schema); this build reads \(engineStatsSchema)")
            }
            throw error
        }
    }

    private static func firstNonWhitespaceByte(in data: Data) -> UInt8? {
        for byte in data {
            switch byte {
            case 0x20, 0x09, 0x0A, 0x0D: continue
            default: return byte
            }
        }
        return nil
    }

    /// Rewrites JSON `null` tokens that appear directly inside JSON arrays
    /// (`[...]`) to `"NaN"` (protobuf JSON NaN) in a single linear UTF-8 scan,
    /// leaving `null` values in JSON objects untouched (protobuf unset) and
    /// ignoring strings. Returns `nil` when no array `null` was found so the
    /// caller can decode the original buffer with zero copies.
    static func replaceNullInJSONArrays(_ data: Data) -> Data? {
        data.withUnsafeBytes { rawBuf -> Data? in
            let bytes = rawBuf.bindMemory(to: UInt8.self)
            let count = bytes.count
            guard count >= 6 else { return nil }  // minimum: `[null]`
            var stack: [Bool] = []  // true = array, false = object
            stack.reserveCapacity(16)
            var out: Data?
            var copyStart = 0
            var i = 0
            let nanQuoted: [UInt8] = [0x22, 0x4E, 0x61, 0x4E, 0x22]  // "NaN"

            while i < count {
                let b = bytes[i]
                if b == 0x22 {  // '"'
                    i += 1
                    while i < count {
                        let c = bytes[i]
                        if c == 0x5C {  // '\\'
                            i += 2
                            continue
                        }
                        if c == 0x22 {
                            i += 1
                            break
                        }
                        i += 1
                    }
                    continue
                }
                switch b {
                case 0x5B:  // '['
                    stack.append(true)
                    i += 1
                case 0x7B:  // '{'
                    stack.append(false)
                    i += 1
                case 0x5D, 0x7D:  // ']', '}'
                    if !stack.isEmpty { stack.removeLast() }
                    i += 1
                case 0x6E:  // 'n' -> possible "null"
                    if stack.last == true,
                        i + 4 <= count,
                        bytes[i + 1] == 0x75,  // 'u'
                        bytes[i + 2] == 0x6C,  // 'l'
                        bytes[i + 3] == 0x6C,  // 'l'
                        i == 0 || Self.isJSONDelimiter(bytes[i - 1]),
                        i + 4 == count || Self.isJSONDelimiter(bytes[i + 4])
                    {
                        if out == nil {
                            var buf = Data()
                            buf.reserveCapacity(count + 64)
                            out = buf
                        }
                        if i > copyStart {
                            out!.append(bytes.baseAddress! + copyStart, count: i - copyStart)
                        }
                        out!.append(contentsOf: nanQuoted)
                        i += 4
                        copyStart = i
                    } else {
                        i += 1
                    }
                default:
                    i += 1
                }
            }
            guard var result = out else { return nil }
            if copyStart < count {
                result.append(bytes.baseAddress! + copyStart, count: count - copyStart)
            }
            return result
        }
    }

    @inline(__always)
    private static func isJSONDelimiter(_ byte: UInt8) -> Bool {
        switch byte {
        case 0x20, 0x09, 0x0A, 0x0D, 0x2C, 0x5B, 0x5D, 0x7B, 0x7D, 0x3A:  // ws , [ ] { } :
            return true
        default:
            return false
        }
    }
}

private protocol EngineStatsSchemaMessage {
    var schema: String { get }
}

extension Micropod_V1_EngineContainerStatsList: EngineStatsSchemaMessage {}
extension Micropod_V1_EngineContainerStatsReply: EngineStatsSchemaMessage {}
extension Micropod_V1_EngineFamilyStatsList: EngineStatsSchemaMessage {}
extension Micropod_V1_EngineMachineStatsReply: EngineStatsSchemaMessage {}

extension Micropod_V1_EngineStatsQuery {
    /// A query from the CLI's and the REST routes' spelling: `since` and
    /// `step` as seconds or a duration (`10m`, `90s`, `2h`), `fields` and
    /// `machine_fields` comma-separated.
    public static func parse(_ values: [String: String]) throws -> Micropod_V1_EngineStatsQuery {
        var query = Micropod_V1_EngineStatsQuery()
        func seconds(_ name: String) throws -> UInt32? {
            guard let raw = values[name], !raw.isEmpty else { return nil }
            guard let value = parseStatsDuration(raw), value > 0, value <= 86_400 else {
                throw MicropodError.message(
                    "invalidArgument: \(name) must be a number of seconds or a duration such as 10m, at most 24h")
            }
            return value
        }
        if let since = try seconds("since") { query.sinceSeconds = since }
        if let step = try seconds("step") { query.stepSeconds = step }
        if let raw = values["after"], !raw.isEmpty {
            guard let after = Int64(raw), after > 0 else {
                throw MicropodError.message("invalidArgument: after must be Unix milliseconds")
            }
            query.afterUnixMs = after
        }
        func list(_ name: String) -> [String] {
            (values[name] ?? "").split(separator: ",").map { $0.trimmingCharacters(in: .whitespaces) }
                .filter { !$0.isEmpty }
        }
        query.fields = list("fields")
        query.machineFields = list("machine_fields")
        if let state = values["state"], !state.isEmpty {
            guard ["all", "running", "exited"].contains(state) else {
                throw MicropodError.message("invalidArgument: state must be running, exited or all")
            }
            query.state = state
        }
        if let labels = values["labels"], !labels.isEmpty {
            guard ["default", "all", "none"].contains(labels) else {
                throw MicropodError.message("invalidArgument: labels must be default, all or none")
            }
            query.labels = labels
        }
        query.family = values["family"] ?? ""
        return query
    }

    /// Seconds in `raw`: a whole number, or a number with an s, m, h or d
    /// unit (`90s`, `10m`, `1.5h`).
    static func parseStatsDuration(_ raw: String) -> UInt32? {
        if let whole = UInt32(raw) { return whole }
        guard let unit = raw.last, let scale = ["s": 1.0, "m": 60.0, "h": 3600.0, "d": 86_400.0][String(unit)],
            let value = Double(raw.dropLast()), value.isFinite, value > 0
        else { return nil }
        let seconds = (value * scale).rounded()
        return seconds <= Double(UInt32.max) ? UInt32(seconds) : nil
    }
}
