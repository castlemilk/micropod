import Foundation
import MicropodCore

/// Minimal Docker Engine API client: HTTP/1.1 over a unix or TCP socket,
/// one connection per request. Attached exec upgrades its connection to
/// the Docker multiplexed byte stream.
public struct DockerClient: Sendable {
    public enum Endpoint: Sendable, Equatable, CustomStringConvertible {
        case unix(String)
        case tcp(host: String, port: UInt16)

        /// `unix:///path`, `/path`, or `tcp://host:port`.
        public static func parse(_ raw: String) throws -> Endpoint {
            if raw.hasPrefix("unix://") { return .unix(String(raw.dropFirst(7))) }
            if raw.hasPrefix("/") { return .unix(raw) }
            if raw.hasPrefix("tcp://") {
                guard let url = URLComponents(string: raw), url.user == nil, url.password == nil,
                    let authorityHost = url.host, !authorityHost.isEmpty,
                    let number = url.port, let port = UInt16(exactly: number)
                else {
                    throw MicropodError.message("invalidArgument: docker endpoint '\(raw)' — want tcp://host:port")
                }
                let host = authorityHost.trimmingCharacters(in: CharacterSet(charactersIn: "[]"))
                guard !host.utf8.contains(0), host == authorityHost || host.contains(":") else {
                    throw MicropodError.message("invalidArgument: docker: invalid TCP hostname")
                }
                return .tcp(host: host, port: port)
            }
            throw MicropodError.message(
                "invalidArgument: docker endpoint '\(raw)' — want unix:///path/docker.sock or tcp://host:port")
        }

        public var description: String {
            switch self {
            case .unix(let path): return "unix://\(path)"
            case .tcp(let host, let port):
                let encoded = host.replacingOccurrences(of: "%", with: "%25")
                let authority = encoded.contains(":") && !encoded.hasPrefix("[") ? "[\(encoded)]" : encoded
                return "tcp://\(authority):\(port)"
            }
        }
    }

    public struct Response: Sendable {
        public let status: Int
        public let body: Data

        func json() throws -> Any {
            try JSONSerialization.jsonObject(with: body.isEmpty ? Data("null".utf8) : body, options: .fragmentsAllowed)
        }

        /// Docker's `{"message": "..."}` error body.
        var message: String {
            ((try? json()) as? [String: Any])?["message"] as? String
                ?? String(decoding: body, as: UTF8.self)
        }
    }

    public let endpoint: Endpoint
    /// Path prefix naming the Engine API version. Docker Engine accepts
    /// older versions; micropod's guest engine only serves 1.44 and later.
    public let apiVersion: String
    public static let defaultAPIVersion = "v1.43"
    private let negotiation: DockerAPINegotiation?

    public init(endpoint: Endpoint, apiVersion: String = DockerClient.defaultAPIVersion) {
        self.endpoint = endpoint
        self.apiVersion = apiVersion
        negotiation = nil
    }

    /// The external Docker adapter negotiates once per endpoint. The native
    /// machine uses the explicitly versioned initializer above.
    init(endpoint: Endpoint, environment: [String: String]) throws {
        self.endpoint = endpoint
        if let version = environment["DOCKER_API_VERSION"], !version.isEmpty {
            guard DockerAPINegotiation.minor(version) != nil else {
                throw MicropodError.message("invalidArgument: invalid DOCKER_API_VERSION '\(version)'")
            }
            apiVersion = "v" + version
            negotiation = nil
        } else {
            apiVersion = Self.defaultAPIVersion
            negotiation = DockerAPINegotiation()
        }
    }

    /// `DOCKER_HOST`, else the stock socket.
    public static func defaultEndpoint(environment: [String: String]) -> String {
        environment["DOCKER_HOST"] ?? "unix:///var/run/docker.sock"
    }

    public var reachable: Bool {
        switch endpoint {
        case .unix(let path): return FileManager.default.fileExists(atPath: path)
        case .tcp: return true
        }
    }

    // MARK: Requests

    public func request(
        _ method: String, _ path: String, query: [String: String] = [:], json body: Any? = nil,
        timeout: Duration = .seconds(120)
    ) async throws -> Response {
        try await request(method, path, query: query, json: body, timeout: timeout, detachedExec: false)
    }

    func startDetachedExec(_ path: String, tty: Bool) async throws {
        try check(
            try await request("POST", path, query: [:], json: ["Detach": true, "Tty": tty], detachedExec: true))
    }

    private func request(
        _ method: String, _ path: String, query: [String: String], json body: Any?,
        timeout: Duration = .seconds(120), detachedExec: Bool
    ) async throws -> Response {
        let payload = try body.map { try JSONSerialization.data(withJSONObject: $0) }
        if !detachedExec, case .unix(let socketPath) = endpoint {
            return try await pooledUnixRequest(
                socketPath: socketPath, method: method, path: path, query: query,
                payload: payload, timeout: timeout)
        }
        return try await withRequestSocket(method, path, query: query, length: payload?.count, timeout: timeout) {
            socket, head in
            try socket.write(head + (payload ?? Data()))
            var reader = HTTPReader(socket: socket)
            let (status, headers) = try reader.readHead()
            let successful = (200..<300).contains(status)
            if detachedExec {
                // An attached response may be a 101 upgrade or a 200 stream.
                // Detect it at the headers, before waiting for EOF.
                let mediaType = headers["content-type"]?.lowercased().split(separator: ";", maxSplits: 1)
                    .first?.trimmingCharacters(in: .whitespaces)
                let attached =
                    mediaType == "application/vnd.docker.raw-stream"
                    || mediaType == "application/vnd.docker.multiplexed-stream"
                if status == 101 || (successful && attached) {
                    throw MicropodError.unsupported(
                        "docker engine returned an attached stream for detached exec")
                }
            }
            let noBody = method.uppercased() == "HEAD" || status == 204 || status == 304
            let body = noBody || (detachedExec && successful) ? Data() : try reader.readBody(headers: headers)
            if status == 400 { negotiation?.invalidate() }
            return Response(status: status, body: body)
        }
    }

    /// Executes a standard HTTP/1.1 request over a pooled keep-alive Unix domain
    /// socket (reusing the underlying vsock stream across sequential/concurrent
    /// Docker API calls, with transparent one-shot reconnect on a stale pooled fd).
    private func pooledUnixRequest(
        socketPath: String, method: String, path: String, query: [String: String],
        payload: Data?, timeout: Duration
    ) async throws -> Response {
        try Task.checkCancellation()
        let box = SocketBox()
        let traceparent = RuntimeTraceContext.traceparent
        let endpoint = self.endpoint
        let negotiation = self.negotiation
        let apiVersion = self.apiVersion
        return try await withTaskCancellationHandler {
            let value = try await withCheckedThrowingContinuation {
                (continuation: CheckedContinuation<Response, Error>) in
                DispatchQueue.global().async {
                    let result = Result<Response, Error> {
                        try box.checkCancellation()
                        let version = try negotiation?.version(endpoint, cancellation: box) ?? apiVersion
                        let headStr = Self.head(
                            method, path, query: query, bodyLength: payload?.count,
                            apiVersion: version, upgrade: false, keepAlive: true, traceparent: traceparent)
                        var wire = Data(headStr.utf8)
                        if let payload { wire.append(payload) }

                        for attempt in 0..<2 {
                            try box.checkCancellation()
                            let pooled = attempt == 0 ? DockerUnixSocketPool.shared.checkout(path: socketPath) : nil
                            let socket: Socket
                            if let pooled {
                                pooled.setTimeout(timeout)
                                socket = pooled
                            } else {
                                socket = try Socket.connect(endpoint, timeout: timeout, cancellation: box)
                            }
                            box.set(socket)
                            do {
                                try box.checkCancellation()
                                try socket.write(wire)
                                var reader = HTTPReader(socket: socket)
                                let (status, headers) = try reader.readHead()
                                let noBody = method.uppercased() == "HEAD" || status == 204 || status == 304
                                let body = noBody ? Data() : try reader.readBody(headers: headers)
                                if status == 400 { negotiation?.invalidate() }
                                let serverClosing = headers["connection"]?.lowercased().contains("close") == true
                                let delimited =
                                    noBody
                                    || headers["content-length"] != nil
                                    || headers["transfer-encoding"]?.lowercased().contains("chunked") == true
                                if !box.cancelled && !serverClosing && delimited && reader.canReuseConnection {
                                    if let reusable = box.releaseForPool() {
                                        DockerUnixSocketPool.shared.checkin(path: socketPath, socket: reusable)
                                    }
                                } else {
                                    box.close()
                                }
                                return Response(status: status, body: body)
                            } catch {
                                box.close()
                                if pooled != nil && !box.cancelled {
                                    continue
                                }
                                throw error
                            }
                        }
                        throw MicropodError.message("unavailable: docker: exhausted connection attempts")
                    }
                    if box.cancelled {
                        continuation.resume(throwing: CancellationError())
                    } else {
                        continuation.resume(with: result)
                    }
                }
            }
            try Task.checkCancellation()
            return value
        } onCancel: {
            box.cancel()
        }
    }

    func withRequestSocket<T: Sendable>(
        _ method: String, _ path: String, query: [String: String] = [:], length: Int?, timeout: Duration?,
        upgrade: Bool = false, perform: @escaping @Sendable (Socket, Data) throws -> T
    ) async throws -> T {
        try Task.checkCancellation()
        let box = SocketBox()
        let traceparent = RuntimeTraceContext.traceparent
        return try await withTaskCancellationHandler {
            let value = try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<T, Error>) in
                DispatchQueue.global().async {
                    let result = Result {
                        try box.checkCancellation()
                        let head = try requestHead(
                            method, path, query: query, length: length, upgrade: upgrade, cancellation: box,
                            traceparent: traceparent)
                        try box.checkCancellation()
                        let socket = try Socket.connect(endpoint, timeout: timeout, cancellation: box)
                        box.set(socket)
                        defer { box.close() }
                        try box.checkCancellation()
                        return try perform(socket, Data(head.utf8))
                    }
                    if box.cancelled {
                        continuation.resume(throwing: CancellationError())
                    } else {
                        continuation.resume(with: result)
                    }
                }
            }
            try Task.checkCancellation()
            return value
        } onCancel: {
            box.cancel()
        }
    }

    /// The status `method path` gets when it asks to upgrade the connection
    /// to `protocol` (`Connection: Upgrade`), read from the status line; the
    /// connection is closed without speaking the new protocol. buildx probes
    /// an engine's `/grpc` this way before choosing its docker driver.
    func upgradeStatus(_ method: String, _ path: String, protocol name: String, timeout: Duration) async throws
        -> Int
    {
        try await withRequestSocket(method, path, length: nil, timeout: timeout) { socket, head in
            try socket.write(Self.upgrading(head, to: name))
            var reader = HTTPReader(socket: socket)
            return try reader.readHead().0
        }
    }

    /// `head` (from `head(…)`, `Connection: close`) asking for `protocol` instead.
    static func upgrading(_ head: Data, to name: String) -> Data {
        let text = String(decoding: head, as: UTF8.self)
        return Data(
            text.replacingOccurrences(of: "Connection: close\r\n", with: "Connection: Upgrade\r\nUpgrade: \(name)\r\n")
                .utf8)
    }

    /// Streams the response body of `method path` into a new file at
    /// `destination` (created exclusively, mode 0644). Non-2xx statuses
    /// throw with Docker's message and create nothing; a failure part way
    /// removes the partial file.
    func download(_ method: String, _ path: String, query: [String: String] = [:], to destination: URL) async throws {
        try await withRequestSocket(method, path, query: query, length: nil, timeout: nil) { socket, head in
            try socket.write(head)
            var reader = HTTPReader(socket: socket)
            let (status, headers) = try reader.readHead()
            guard (200..<300).contains(status) else {
                let body = try reader.readBody(headers: headers, limit: 1 << 20)
                throw DockerClient.error(status: status, Response(status: status, body: body).message)
            }
            let fd = open(destination.path, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC, 0o644)
            guard fd >= 0 else { throw Socket.posix("create \(destination.path)") }
            var complete = false
            defer {
                close(fd)
                if !complete { unlink(destination.path) }
            }
            try reader.readBody(headers: headers) { chunk in
                try chunk.withUnsafeBytes { raw in
                    var offset = 0
                    while offset < raw.count {
                        let n = Darwin.write(fd, raw.baseAddress! + offset, raw.count - offset)
                        if n < 0, errno == EINTR { continue }
                        guard n > 0 else { throw Socket.posix("write \(destination.path)") }
                        offset += n
                    }
                }
            }
            guard fsync(fd) == 0 else { throw Socket.posix("fsync \(destination.path)") }
            complete = true
        }
    }

    /// Sends the file at `source` as the request body of `method path`
    /// (`Content-Type: contentType`, its length up front) and returns the
    /// response.
    func upload(
        _ method: String, _ path: String, query: [String: String] = [:], from source: URL, contentType: String
    ) async throws -> Response {
        let fd = open(source.path, O_RDONLY | O_CLOEXEC)
        guard fd >= 0 else { throw Socket.posix("open \(source.path)") }
        defer { close(fd) }
        var info = stat()
        guard fstat(fd, &info) == 0 else { throw Socket.posix("stat \(source.path)") }
        guard (info.st_mode & S_IFMT) == S_IFREG else {
            throw MicropodError.message("invalidArgument: \(source.path) is not a regular file")
        }
        let length = Int(info.st_size)
        return try await withRequestSocket(method, path, query: query, length: length, timeout: nil) { socket, head in
            let text = String(decoding: head, as: UTF8.self)
                .replacingOccurrences(
                    of: "Content-Type: application/json\r\n", with: "Content-Type: \(contentType)\r\n")
            try socket.write(Data(text.utf8))
            let chunkSize = min(1 << 20, max(1, length))
            let buffer = UnsafeMutableRawBufferPointer.allocate(byteCount: chunkSize, alignment: 64)
            defer { buffer.deallocate() }
            var sent = 0
            while sent < length {
                let n = Darwin.read(fd, buffer.baseAddress!, min(chunkSize, length - sent))
                if n < 0, errno == EINTR { continue }
                guard n > 0 else {
                    throw MicropodError.message(
                        "internal: docker: \(source.path) ended after \(sent) of \(length) bytes")
                }
                try socket.write(Data(bytesNoCopy: buffer.baseAddress!, count: n, deallocator: .none))
                sent += n
            }
            var reader = HTTPReader(socket: socket)
            let (status, headers) = try reader.readHead()
            let body = status == 204 ? Data() : try reader.readBody(headers: headers, limit: 64 << 20)
            if status == 400 { negotiation?.invalidate() }
            return Response(status: status, body: body)
        }
    }

    /// Streaming body (logs follow, pull progress): yields raw body chunks as
    /// they arrive. Non-2xx statuses throw with Docker's message.
    public func stream(_ method: String, _ path: String, query: [String: String] = [:])
        -> AsyncThrowingStream<Data, Error>
    {
        let endpoint = self.endpoint
        let traceparent = RuntimeTraceContext.traceparent
        return AsyncThrowingStream { continuation in
            let box = SocketBox()
            DispatchQueue.global().async {
                do {
                    let head = try requestHead(
                        method, path, query: query, length: nil, cancellation: box, traceparent: traceparent)
                    let socket = try Socket.connect(endpoint, timeout: nil, cancellation: box)
                    box.set(socket)
                    defer { box.close() }
                    try socket.write(Data(head.utf8))
                    var reader = HTTPReader(socket: socket)
                    let (status, headers) = try reader.readHead()
                    guard (200..<300).contains(status) else {
                        if status == 400 { negotiation?.invalidate() }
                        let body = try reader.readBody(headers: headers)
                        throw DockerClient.error(status: status, Response(status: status, body: body).message)
                    }
                    if method.uppercased() != "HEAD" && status != 204 {
                        try reader.readBody(headers: headers) { continuation.yield($0) }
                    }
                    continuation.finish()
                } catch {
                    continuation.finish(throwing: box.cancelled ? CancellationError() : error)
                }
            }
            continuation.onTermination = { _ in box.cancel() }
        }
    }

    /// Called on the blocking I/O queue because a new external endpoint may need a handshake.
    func requestHead(
        _ method: String, _ path: String, query: [String: String] = [:], length: Int?, upgrade: Bool = false,
        cancellation: SocketBox? = nil, traceparent: String? = nil
    ) throws -> String {
        let version = try negotiation?.version(endpoint, cancellation: cancellation) ?? apiVersion
        return Self.head(
            method, path, query: query, bodyLength: length, apiVersion: version, upgrade: upgrade,
            traceparent: traceparent)
    }

    static func head(
        _ method: String, _ path: String, query: [String: String], bodyLength: Int?,
        apiVersion: String = defaultAPIVersion, upgrade: Bool = false, keepAlive: Bool = false,
        traceparent: String? = nil
    ) -> String {
        var target = apiVersion.isEmpty ? path : "/\(apiVersion)\(path)"
        if !query.isEmpty {
            var comps = URLComponents()
            comps.queryItems = query.sorted { $0.key < $1.key }.map { URLQueryItem(name: $0.key, value: $0.value) }
            target += "?" + (comps.percentEncodedQuery ?? "")
        }
        var head = "\(method) \(target) HTTP/1.1\r\nHost: docker\r\nUser-Agent: micropod\r\n"
        if upgrade {
            head += "Connection: Upgrade\r\nUpgrade: tcp\r\n"
        } else if keepAlive {
            head += "Connection: keep-alive\r\n"
        } else {
            head += "Connection: close\r\n"
        }
        if let traceparent = RuntimeTraceContext.validated(traceparent) {
            head += "traceparent: \(traceparent)\r\n"
        }
        if let bodyLength {
            head += "Content-Type: application/json\r\nContent-Length: \(bodyLength)\r\n"
        }
        return head + "\r\n"
    }

    /// Docker status → the `code: message` convention ConnectCodeMapping reads.
    static func error(status: Int, _ message: String) -> MicropodError {
        let code: String
        switch status {
        case 400: code = "invalidArgument"
        case 404: code = "notFound"
        case 409: code = "alreadyExists"
        case 304: code = "failedPrecondition"
        default: code = "internal"
        }
        return .message("\(code): docker: \(message)")
    }

    /// Throws unless `status` is 2xx (or in `also`).
    @discardableResult
    func check(_ response: Response, also: Set<Int> = []) throws -> Response {
        guard (200..<300).contains(response.status) || also.contains(response.status) else {
            throw Self.error(status: response.status, response.message)
        }
        return response
    }

    /// Splits Docker's multiplexed stdio stream (8-byte frame headers:
    /// stream id, 3 pad bytes, big-endian length) into (stdout, stderr).
    /// A TTY stream has no framing and is returned as stdout.
    public static func demux(_ data: Data) -> (stdout: Data, stderr: Data) {
        let count = data.count
        guard count >= 8 else { return (data, Data()) }
        var isMultiplexed = false
        data.withUnsafeBytes { raw in
            let p = raw.bindMemory(to: UInt8.self)
            isMultiplexed = p[0] <= 2 && p[1] == 0 && p[2] == 0 && p[3] == 0
        }
        guard isMultiplexed else { return (data, Data()) }
        var out = Data()
        var err = Data()
        out.reserveCapacity(count)
        let base = data.startIndex
        var offset = 0
        data.withUnsafeBytes { raw in
            let p = raw.bindMemory(to: UInt8.self)
            while offset + 8 <= count {
                let kind = p[offset]
                let length =
                    Int(p[offset + 4]) << 24 | Int(p[offset + 5]) << 16 | Int(p[offset + 6]) << 8
                    | Int(p[offset + 7])
                let start = offset + 8
                let end = min(start + length, count)
                let slice = data[(base + start)..<(base + end)]
                if kind == 2 { err.append(slice) } else { out.append(slice) }
                offset = end
            }
        }
        return (out, err)
    }
}

// MARK: - Socket plumbing

final class SocketBox: @unchecked Sendable {
    private let lock = NSLock()
    private var socket: Socket?
    private var didCancel = false

    var cancelled: Bool { lock.withLock { didCancel } }

    func checkCancellation() throws {
        if cancelled { throw CancellationError() }
    }

    func set(_ socket: Socket) {
        lock.lock()
        defer { lock.unlock() }
        self.socket = socket
        if didCancel { socket.shutdown() }
    }

    func cancel() {
        lock.lock()
        defer { lock.unlock() }
        didCancel = true
        socket?.shutdown()
    }

    func close() {
        lock.withLock {
            socket?.close()
            socket = nil
        }
    }

    func releaseForPool() -> Socket? {
        lock.withLock {
            guard !didCancel, let s = socket else { return nil }
            socket = nil
            return s
        }
    }
}

/// Bounded HTTP/1.1 keep-alive connection pool for Unix domain Docker sockets.
final class DockerUnixSocketPool: @unchecked Sendable {
    static let shared = DockerUnixSocketPool()
    private static let maxIdlePerPath = 8
    private static let idleTTL: Duration = .seconds(15)

    private struct Entry {
        let socket: Socket
        let storedAt: ContinuousClock.Instant
    }

    private let lock = NSLock()
    private var idle: [String: [Entry]] = [:]

    func checkout(path: String) -> Socket? {
        let now = ContinuousClock.now
        var stale: [Socket] = []
        let chosen: Socket? = lock.withLock {
            guard var list = idle[path], !list.isEmpty else { return nil }
            var found: Socket?
            while let entry = list.popLast() {
                if now - entry.storedAt > Self.idleTTL || !entry.socket.isHealthyIdle() {
                    stale.append(entry.socket)
                    continue
                }
                found = entry.socket
                break
            }
            if list.isEmpty {
                idle.removeValue(forKey: path)
            } else {
                idle[path] = list
            }
            return found
        }
        for s in stale { s.close() }
        return chosen
    }

    func checkin(path: String, socket: Socket) {
        let now = ContinuousClock.now
        var toClose: Socket?
        lock.withLock {
            var list = idle[path] ?? []
            if list.count >= Self.maxIdlePerPath {
                toClose = list.removeFirst().socket
            }
            list.append(Entry(socket: socket, storedAt: now))
            idle[path] = list
        }
        toClose?.close()
    }
}

final class Socket: @unchecked Sendable {
    let fd: Int32

    private init(fd: Int32) { self.fd = fd }

    static func connect(_ endpoint: DockerClient.Endpoint, timeout: Duration?, cancellation: SocketBox? = nil) throws
        -> Socket
    {
        let fd: Int32
        switch endpoint {
        case .unix(let path):
            fd = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
            guard fd >= 0 else { throw Self.posix("socket") }
            var addr = sockaddr_un()
            addr.sun_family = sa_family_t(AF_UNIX)
            let capacity = MemoryLayout.size(ofValue: addr.sun_path)
            guard path.utf8.count < capacity else {
                Darwin.close(fd)
                throw MicropodError.message("invalidArgument: socket path too long: \(path)")
            }
            withUnsafeMutableBytes(of: &addr.sun_path) { raw in
                raw.copyBytes(from: path.utf8)
                raw[path.utf8.count] = 0
            }
            let rc = withUnsafePointer(to: &addr) {
                $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    Darwin.connect(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
                }
            }
            guard rc == 0 else {
                let err = Self.posix("connect \(path)")
                Darwin.close(fd)
                throw err
            }
        case .tcp(let host, let port):
            fd = try DockerTCPConnection.connect(
                host: host, port: port, timeout: timeout ?? .seconds(120), cancellation: cancellation)
        }
        var one: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
        if case .unix = endpoint {
            // Raise macOS AF_UNIX socket buffers from the 8 KiB default to 512 KiB
            // (falling back to 256 KiB) to avoid chunk fragmentation over vsock streams.
            var bufSize: Int32 = 512 * 1024
            var fallback: Int32 = 256 * 1024
            if setsockopt(fd, SOL_SOCKET, SO_SNDBUF, &bufSize, socklen_t(MemoryLayout<Int32>.size)) != 0 {
                setsockopt(fd, SOL_SOCKET, SO_SNDBUF, &fallback, socklen_t(MemoryLayout<Int32>.size))
            }
            if setsockopt(fd, SOL_SOCKET, SO_RCVBUF, &bufSize, socklen_t(MemoryLayout<Int32>.size)) != 0 {
                setsockopt(fd, SOL_SOCKET, SO_RCVBUF, &fallback, socklen_t(MemoryLayout<Int32>.size))
            }
        }
        if let timeout {
            var tv = Self.timevalValue(timeout)
            setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, socklen_t(MemoryLayout<timeval>.size))
        }
        return Socket(fd: fd)
    }

    private static func timevalValue(_ timeout: Duration?) -> timeval {
        guard let timeout else { return timeval(tv_sec: 0, tv_usec: 0) }
        let c = timeout.components
        let secs = max(0, Int(c.seconds))
        let usecs = max(0, Int32(c.attoseconds / 1_000_000_000_000))
        if secs == 0, usecs == 0, timeout > .zero {
            return timeval(tv_sec: 0, tv_usec: 1)
        }
        return timeval(tv_sec: secs, tv_usec: usecs)
    }

    func setTimeout(_ timeout: Duration?) {
        var tv = Self.timevalValue(timeout)
        setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, socklen_t(MemoryLayout<timeval>.size))
    }

    /// Zero-wait health check for an idle keep-alive socket: returns true iff no
    /// EOF/HUP/ERR or unexpected unread bytes are pending.
    func isHealthyIdle() -> Bool {
        var pfd = pollfd(fd: fd, events: Int16(POLLIN | POLLHUP | POLLERR), revents: 0)
        let rc = Darwin.poll(&pfd, 1, 0)
        return rc == 0
    }

    static func posix(_ what: String) -> MicropodError {
        .message("unavailable: docker: \(what): \(String(cString: strerror(errno)))")
    }

    func write(_ data: Data) throws {
        try data.withUnsafeBytes { raw in
            var sent = 0
            while sent < raw.count {
                let count = Darwin.write(fd, raw.baseAddress! + sent, raw.count - sent)
                if count < 0 && errno == EINTR { continue }
                guard count > 0 else { throw Self.posix("write") }
                sent += count
            }
        }
    }

    /// Up to `max` bytes; empty at EOF.
    func read(max: Int = 65536) throws -> Data {
        guard let buffer = malloc(max) else { throw POSIXError(.ENOMEM) }
        while true {
            let n = Darwin.read(fd, buffer, max)
            if n < 0, errno == EINTR { continue }
            if n > 0 { return Data(bytesNoCopy: buffer, count: n, deallocator: .free) }
            let error = n < 0 ? Self.posix("read") : nil
            free(buffer)
            if let error { throw error }
            return Data()
        }
    }

    /// Reads up to `max` bytes into a caller-owned buffer (0 heap allocs); returns 0 at EOF.
    func read(into buffer: UnsafeMutableRawPointer, max: Int) throws -> Int {
        while true {
            let n = Darwin.read(fd, buffer, max)
            if n < 0, errno == EINTR { continue }
            if n >= 0 { return n }
            throw Self.posix("read")
        }
    }

    func shutdown() { Darwin.shutdown(fd, SHUT_RDWR) }
    func close() { Darwin.close(fd) }
}

/// Buffered HTTP/1.1 response reader: status line + headers, then a
/// Content-Length, chunked, or read-to-EOF body.
struct HTTPReader {
    let socket: Socket
    private static let headerLimit = 1_048_576
    private static let crlf = Data([0x0d, 0x0a])
    private static let scratchSize = 65536
    private var buffer = Data()
    private var readOffset = 0
    private var scratch: [UInt8] = Array(repeating: 0, count: scratchSize)
    private var eof = false

    init(socket: Socket) {
        self.socket = socket
        self.buffer.reserveCapacity(16384)
    }

    private var availableCount: Int { buffer.count - readOffset }
    var canReuseConnection: Bool { !eof && availableCount == 0 }

    private mutating func compactIfNeeded() {
        if readOffset == buffer.count {
            buffer.removeAll(keepingCapacity: true)
            readOffset = 0
        } else if readOffset >= 32768 {
            buffer.removeSubrange(buffer.startIndex..<(buffer.startIndex + readOffset))
            readOffset = 0
        }
    }

    private mutating func fill() throws -> Bool {
        guard !eof else { return false }
        compactIfNeeded()
        let n = try scratch.withUnsafeMutableBytes { raw in
            try socket.read(into: raw.baseAddress!, max: raw.count)
        }
        if n == 0 {
            eof = true
            return false
        }
        buffer.append(contentsOf: scratch[0..<n])
        return true
    }

    private mutating func line() throws -> String? {
        while true {
            let searchStart = buffer.startIndex + readOffset
            if let range = buffer.range(of: Self.crlf, in: searchStart..<buffer.endIndex) {
                guard range.lowerBound - searchStart <= Self.headerLimit else {
                    throw MicropodError.message("internal: docker: oversized HTTP line")
                }
                let line = String(decoding: buffer[searchStart..<range.lowerBound], as: UTF8.self)
                readOffset = range.upperBound - buffer.startIndex
                compactIfNeeded()
                return line
            }
            guard availableCount <= Self.headerLimit else {
                throw MicropodError.message("internal: docker: oversized HTTP line")
            }
            guard try fill() else { return nil }
        }
    }

    private mutating func consume(_ count: Int, emit: (Data) throws -> Void) throws {
        var remaining = count
        while remaining > 0 {
            if availableCount == 0, try !fill() {
                throw MicropodError.message("unavailable: docker: truncated response body")
            }
            let length = min(remaining, availableCount)
            let start = buffer.startIndex + readOffset
            try emit(buffer[start..<(start + length)])
            readOffset += length
            compactIfNeeded()
            remaining -= length
        }
    }

    mutating func readHead() throws -> (Int, [String: String]) {
        guard let status = try line() else { throw MicropodError.message("unavailable: docker: empty response") }
        let parts = status.split(separator: " ", maxSplits: 2)
        guard parts.count >= 2, let code = Int(parts[1]) else {
            throw MicropodError.message("internal: docker: bad status line '\(status)'")
        }
        return (code, try readFields())
    }

    private mutating func readFields() throws -> [String: String] {
        var headers: [String: String] = [:]
        var headerBytes = 0
        while true {
            guard let line = try line() else {
                throw MicropodError.message("unavailable: docker: truncated HTTP headers")
            }
            if line.isEmpty { break }
            headerBytes += line.utf8.count + 2
            guard headerBytes <= Self.headerLimit else {
                throw MicropodError.message("internal: docker: oversized HTTP headers")
            }
            guard let colon = line.firstIndex(of: ":") else { continue }
            headers[line[..<colon].lowercased()] = line[line.index(after: colon)...]
                .trimmingCharacters(in: .whitespaces)
        }
        return headers
    }

    mutating func readBody(headers: [String: String], limit: Int = .max) throws -> Data {
        var out = Data()
        try readBody(headers: headers) { chunk in
            guard chunk.count <= limit - out.count else {
                throw MicropodError.message("internal: docker: oversized response body")
            }
            out.append(chunk)
        }
        return out
    }

    mutating func readBody(headers: [String: String], chunk emit: (Data) throws -> Void) throws {
        if headers["transfer-encoding"]?.lowercased().contains("chunked") == true {
            while true {
                guard let sizeLine = try line(), let size = Int(sizeLine.prefix { $0 != ";" }, radix: 16), size >= 0
                else {
                    throw MicropodError.message("unavailable: docker: invalid HTTP chunk length")
                }
                if size == 0 {
                    _ = try readFields()
                    return
                }
                try consume(size, emit: emit)
                guard try line() == "" else {
                    throw MicropodError.message("unavailable: docker: incomplete HTTP chunk")
                }
            }
        } else if let lengthHeader = headers["content-length"] {
            guard let length = Int(lengthHeader), length >= 0 else {
                throw MicropodError.message("unavailable: docker: invalid Content-Length")
            }
            try consume(length, emit: emit)
        } else {
            if availableCount > 0 {
                let start = buffer.startIndex + readOffset
                try emit(buffer[start..<buffer.endIndex])
                buffer.removeAll(keepingCapacity: true)
                readOffset = 0
            }
            while !eof {
                let n = try scratch.withUnsafeMutableBytes { raw in
                    try socket.read(into: raw.baseAddress!, max: raw.count)
                }
                if n == 0 {
                    eof = true
                } else {
                    try emit(Data(scratch[0..<n]))
                }
            }
        }
    }
}
