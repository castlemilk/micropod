import Darwin
import Foundation
import MicropodCore

/// Client for `vmm/guest-init`'s multiplexed AF_VSOCK exec/PTY server (guest port 2380),
/// exposed on a host Unix domain socket by `micropod-vmm --vsock-expose <sock>:2380`.
public enum HVFVsockExecClient {
    public static let guestPort: UInt16 = 2380
    /// Hard ceiling on a single framed message payload (4 MiB) to bound guest-to-host memory.
    public static let maxFramePayloadBytes: UInt32 = 4 * 1024 * 1024

    public enum FrameReadResult: Equatable, Sendable {
        case frame(UInt8, Data)
        case eof
        case oversized(UInt32)
    }

    private static let frameExecReq: UInt8 = 0x01
    private static let frameStdin: UInt8 = 0x02
    private static let frameStdinEOF: UInt8 = 0x03
    private static let frameResize: UInt8 = 0x04
    private static let frameSignal: UInt8 = 0x05
    public static let framePing: UInt8 = 0x06

    private static let frameExecAck: UInt8 = 0x10
    private static let frameStdout: UInt8 = 0x11
    private static let frameStderr: UInt8 = 0x12
    private static let frameExit: UInt8 = 0x13
    private static let frameError: UInt8 = 0x14
    public static let framePong: UInt8 = 0x16

    public struct ExecRequest: Codable, Sendable, Equatable {
        public var argv: [String]
        public var env: [String]
        public var workdir: String?
        public var tty: Bool
        public var cols: UInt16
        public var rows: UInt16
        public var uid: UInt32
        public var gid: UInt32
        public var user: String?
        public var poweroffOnExit: Bool

        private enum CodingKeys: String, CodingKey {
            case argv, env, workdir, tty, cols, rows, uid, gid, user
            case poweroffOnExit = "poweroff_on_exit"
        }

        public init(
            argv: [String],
            env: [String] = [],
            workdir: String? = nil,
            tty: Bool = false,
            cols: UInt16 = 80,
            rows: UInt16 = 24,
            uid: UInt32 = 0,
            gid: UInt32 = 0,
            user: String? = nil,
            poweroffOnExit: Bool = false
        ) {
            self.argv = argv
            self.env = env
            self.workdir = workdir
            self.tty = tty
            self.cols = cols
            self.rows = rows
            self.uid = uid
            self.gid = gid
            self.user = user
            self.poweroffOnExit = poweroffOnExit
        }
    }

    /// Encode a 5-byte binary frame `[type:1][len:4 BE][payload]`.
    public static func encodeFrame(type: UInt8, payload: Data = Data()) -> Data {
        var out = Data(capacity: 5 + payload.count)
        out.append(type)
        var len = UInt32(payload.count).bigEndian
        withUnsafeBytes(of: &len) { out.append(contentsOf: $0) }
        out.append(payload)
        return out
    }

    public static func encodeResize(cols: UInt16, rows: UInt16) -> Data {
        var payload = Data(capacity: 4)
        var c = cols.bigEndian
        var r = rows.bigEndian
        withUnsafeBytes(of: &c) { payload.append(contentsOf: $0) }
        withUnsafeBytes(of: &r) { payload.append(contentsOf: $0) }
        return encodeFrame(type: frameResize, payload: payload)
    }

    public static func encodeSignal(_ signum: Int32) -> Data {
        var payload = Data(capacity: 4)
        var s = UInt32(bitPattern: signum).bigEndian
        withUnsafeBytes(of: &s) { payload.append(contentsOf: $0) }
        return encodeFrame(type: frameSignal, payload: payload)
    }

    /// Connect to a Unix domain socket exposed by `micropod-vmm --vsock-expose`.
    public static func connectUnix(path: String) throws -> Int32 {
        let fd = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else {
            throw MicropodError.message("socket(AF_UNIX): \(String(cString: strerror(errno)))")
        }
        var one: Int32 = 1
        _ = Darwin.setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &one, socklen_t(MemoryLayout<Int32>.size))
        var sockBuf: Int32 = 256 * 1024
        _ = Darwin.setsockopt(fd, SOL_SOCKET, SO_SNDBUF, &sockBuf, socklen_t(MemoryLayout<Int32>.size))
        _ = Darwin.setsockopt(fd, SOL_SOCKET, SO_RCVBUF, &sockBuf, socklen_t(MemoryLayout<Int32>.size))

        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let bytes = Array(path.utf8)
        guard bytes.count < MemoryLayout.size(ofValue: addr.sun_path) else {
            Darwin.close(fd)
            throw MicropodError.message("unix socket path too long: \(path)")
        }
        withUnsafeMutableBytes(of: &addr.sun_path) { raw in
            for (i, b) in bytes.enumerated() {
                raw[i] = b
            }
            raw[bytes.count] = 0
        }
        let len = socklen_t(MemoryLayout.size(ofValue: addr))
        let rc = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                Darwin.connect(fd, sa, len)
            }
        }
        if rc != 0 {
            let err = errno
            Darwin.close(fd)
            throw MicropodError.message("connect(\(path)): \(String(cString: strerror(err)))")
        }
        return fd
    }

    /// Wait until the guest exec daemon answers a zero-spawn `framePing` -> `framePong`
    /// readiness probe on `socketPath` (used by `micropod vm start` to avoid forking `/bin/true`).
    public static func ping(
        socketPath: String,
        bootTimeout: Duration = .seconds(15),
        isVMAlive: (@Sendable () -> Bool)? = nil
    ) async throws {
        let deadline = ContinuousClock.now + bootTimeout
        let pingFrame = encodeFrame(type: framePing)
        var attempts = 0
        while true {
            try Task.checkCancellation()
            if let isVMAlive, !isVMAlive() {
                throw MicropodError.message("guest VM exited before exec daemon became ready")
            }
            if ContinuousClock.now >= deadline {
                throw MicropodError.message("timed out waiting for guest VM exec daemon")
            }
            let retryDelay: Duration = attempts < 10 ? .microseconds(500) : .milliseconds(1)
            attempts += 1
            guard let fd = try? connectUnix(path: socketPath) else {
                try await Task.sleep(for: retryDelay)
                continue
            }
            defer { Darwin.close(fd) }
            if writeAll(fd: fd, data: pingFrame) {
                while ContinuousClock.now < deadline {
                    try Task.checkCancellation()
                    if let isVMAlive, !isVMAlive() {
                        throw MicropodError.message("guest VM exited before exec daemon became ready")
                    }
                    var pfd = pollfd(fd: fd, events: Int16(POLLIN | POLLHUP | POLLERR), revents: 0)
                    let prc = Darwin.poll(&pfd, 1, 20)
                    if prc < 0 && errno == EINTR { continue }
                    if prc == 0 { continue }
                    if (pfd.revents & Int16(POLLIN)) != 0 {
                        switch readFrameResult(fd: fd) {
                        case .frame(let type, let payload):
                            if type == framePong {
                                return
                            }
                            // Backwards-compatibility with older initrds that predate framePing (0x06):
                            // receiving `expected EXEC_REQ` proves port 2380 is already bound & ready.
                            if type == frameError {
                                let msg = String(decoding: payload, as: UTF8.self)
                                if msg.contains("expected EXEC_REQ") {
                                    return
                                }
                                throw MicropodError.message("guest exec ping: \(msg)")
                            }
                        case .oversized(let len):
                            throw MicropodError.message(
                                "protocolError: guest exec frame payload (\(len) bytes) exceeds maximum "
                                    + "\(maxFramePayloadBytes) bytes")
                        case .eof:
                            break
                        }
                    }
                    break
                }
            }
            try await Task.sleep(for: retryDelay)
        }
    }

    /// Wait until the guest exec daemon accepts a connection on `socketPath` and
    /// execute `request`, streaming stdin/stdout/stderr and returning the guest exit code.
    public static func run(
        socketPath: String,
        request: ExecRequest,
        interactive: Bool,
        bootTimeout: Duration = .seconds(20),
        commandTimeoutSeconds: Int64? = nil,
        isVMAlive: (@Sendable () -> Bool)? = nil,
        stdoutWriter: (@Sendable (Data) -> Void)? = nil,
        stderrWriter: (@Sendable (Data) -> Void)? = nil
    ) async throws -> Int32 {
        // Wait for the guest init to start serving AF_VSOCK port 2380.
        // Because micropod-vmm accepts on the host Unix socket before dialing the guest,
        // a connection before guest-init binds port 2380 closes immediately with EOF/EPIPE;
        // retry until we get a live handshake or the VM exits.
        let deadline = ContinuousClock.now + bootTimeout
        var req = request
        var savedTermios: termios?
        if req.tty && isatty(STDIN_FILENO) == 1 {
            var ws = winsize()
            if ioctl(STDIN_FILENO, TIOCGWINSZ, &ws) == 0 && ws.ws_col > 0 && ws.ws_row > 0 {
                req.cols = ws.ws_col
                req.rows = ws.ws_row
            }
        }
        let reqPayload = try JSONEncoder().encode(req)
        let reqFrame = encodeFrame(type: frameExecReq, payload: reqPayload)

        var sockFD: Int32 = -1
        var firstFrame: (UInt8, Data)?
        var connectAttempts = 0
        while true {
            try Task.checkCancellation()
            if let isVMAlive, !isVMAlive() {
                throw MicropodError.message("guest VM exited before exec daemon became ready")
            }
            if ContinuousClock.now >= deadline {
                throw MicropodError.message("timed out waiting for guest VM exec daemon")
            }
            let retryDelay: Duration = connectAttempts < 10 ? .microseconds(500) : .milliseconds(1)
            connectAttempts += 1
            guard let fd = try? connectUnix(path: socketPath) else {
                try await Task.sleep(for: retryDelay)
                continue
            }
            if writeAll(fd: fd, data: reqFrame) {
                // Wait for the guest's frameExecAck (or early frameError/frameStdout/frameExit).
                // While the guest is still booting, micropod-vmm holds the pending
                // VIRTIO_VSOCK_OP_REQUEST and closes the host socket with EOF once the guest
                // kernel resets port 2380 before guest-init binds it.
                var accepted = false
                while ContinuousClock.now < deadline {
                    try Task.checkCancellation()
                    if let isVMAlive, !isVMAlive() {
                        Darwin.close(fd)
                        throw MicropodError.message("guest VM exited before exec daemon became ready")
                    }
                    var pfd = pollfd(fd: fd, events: Int16(POLLIN | POLLHUP | POLLERR), revents: 0)
                    let prc = Darwin.poll(&pfd, 1, 20)
                    if prc < 0 && errno == EINTR { continue }
                    if prc == 0 { continue }
                    if (pfd.revents & Int16(POLLIN)) != 0 {
                        switch readFrameResult(fd: fd) {
                        case .frame(let type, let payload):
                            sockFD = fd
                            if type != frameExecAck {
                                firstFrame = (type, payload)
                            }
                            accepted = true
                        case .oversized(let len):
                            Darwin.close(fd)
                            throw MicropodError.message(
                                "protocolError: guest exec frame payload (\(len) bytes) exceeds maximum "
                                    + "\(maxFramePayloadBytes) bytes")
                        case .eof:
                            break
                        }
                    }
                    break
                }
                if accepted {
                    break
                }
            }
            Darwin.close(fd)
            try await Task.sleep(for: retryDelay)
        }
        let connectedFD = sockFD
        defer { if connectedFD >= 0 { Darwin.close(connectedFD) } }

        // Enter raw terminal mode only after the guest accepted the session.
        if req.tty && isatty(STDIN_FILENO) == 1 {
            var raw = termios()
            if tcgetattr(STDIN_FILENO, &raw) == 0 {
                savedTermios = raw
                cfmakeraw(&raw)
                _ = tcsetattr(STDIN_FILENO, TCSANOW, &raw)
            }
        }
        defer {
            if var saved = savedTermios {
                _ = tcsetattr(STDIN_FILENO, TCSANOW, &saved)
            }
        }

        let writeLock = NSLock()
        let sendFrame: @Sendable (Data) -> Void = { frame in
            writeLock.withLock {
                _ = writeAll(fd: connectedFD, data: frame)
            }
        }

        // Forward stdin when interactive or TTY.
        let stopStdin = AtomicFlag()
        var stdinThread: Thread?
        if interactive || req.tty {
            let t = Thread {
                var buf = [UInt8](repeating: 0, count: 16 * 1024)
                while !stopStdin.isSet {
                    var pfd = pollfd(fd: STDIN_FILENO, events: Int16(POLLIN), revents: 0)
                    let r = Darwin.poll(&pfd, 1, 50)
                    if r <= 0 { continue }
                    let n = Darwin.read(STDIN_FILENO, &buf, buf.count)
                    if n > 0 {
                        sendFrame(encodeFrame(type: frameStdin, payload: Data(buf[0..<n])))
                    } else {
                        sendFrame(encodeFrame(type: frameStdinEOF))
                        break
                    }
                }
            }
            t.start()
            stdinThread = t
        } else {
            sendFrame(encodeFrame(type: frameStdinEOF))
        }

        // Forward SIGWINCH resizes in TTY mode and SIGTERM/SIGHUP (plus SIGINT when not raw TTY)
        // to the guest process group over frameSignal.
        var signalSources: [(Int32, DispatchSourceSignal)] = []
        let sigQueue = DispatchQueue.global(qos: .userInteractive)
        if req.tty && isatty(STDIN_FILENO) == 1 {
            signal(SIGWINCH, SIG_IGN)
            let src = DispatchSource.makeSignalSource(signal: SIGWINCH, queue: sigQueue)
            src.setEventHandler {
                var ws = winsize()
                if ioctl(STDIN_FILENO, TIOCGWINSZ, &ws) == 0 && ws.ws_col > 0 && ws.ws_row > 0 {
                    sendFrame(encodeResize(cols: ws.ws_col, rows: ws.ws_row))
                }
            }
            src.resume()
            signalSources.append((SIGWINCH, src))
        }
        var forwardedSignals: [Int32] = [SIGTERM, SIGHUP]
        if !(req.tty && isatty(STDIN_FILENO) == 1) {
            forwardedSignals.append(SIGINT)
        }
        for sig in forwardedSignals {
            signal(sig, SIG_IGN)
            let src = DispatchSource.makeSignalSource(signal: sig, queue: sigQueue)
            src.setEventHandler {
                sendFrame(encodeSignal(sig))
            }
            src.resume()
            signalSources.append((sig, src))
        }
        defer {
            stopStdin.set()
            for (sig, src) in signalSources {
                src.cancel()
                signal(sig, SIG_DFL)
            }
            _ = stdinThread
        }

        // Optional command timeout killer.
        let timedOut = AtomicFlag()
        var timeoutTask: Task<Void, Never>?
        if let secs = commandTimeoutSeconds, secs > 0 {
            timeoutTask = Task {
                try? await Task.sleep(for: .seconds(secs))
                if !Task.isCancelled {
                    timedOut.set()
                    sendFrame(encodeSignal(SIGKILL))
                }
            }
        }
        defer { timeoutTask?.cancel() }

        let outWrite: @Sendable (Data) -> Void =
            stdoutWriter ?? { data in
                _ = writeAll(fd: STDOUT_FILENO, data: data)
            }
        let errWrite: @Sendable (Data) -> Void =
            stderrWriter ?? { data in
                _ = writeAll(fd: STDERR_FILENO, data: data)
            }

        func handleFrame(_ type: UInt8, _ payload: Data) throws -> Int32? {
            switch type {
            case frameStdout:
                if !payload.isEmpty { outWrite(payload) }
                return nil
            case frameStderr:
                if !payload.isEmpty { errWrite(payload) }
                return nil
            case frameExit:
                guard payload.count >= 4 else { return 0 }
                let raw = payload.withUnsafeBytes { $0.loadUnaligned(as: UInt32.self).bigEndian }
                return Int32(bitPattern: raw)
            case frameError:
                let msg = String(decoding: payload, as: UTF8.self)
                throw MicropodError.message("guest exec: \(msg)")
            default:
                return nil
            }
        }

        if let (t, p) = firstFrame, let code = try handleFrame(t, p) {
            return timedOut.isSet ? 124 : code
        }

        while true {
            switch readFrameResult(fd: connectedFD) {
            case .frame(let type, let payload):
                if let code = try handleFrame(type, payload) {
                    return timedOut.isSet ? 124 : code
                }
            case .oversized(let len):
                throw MicropodError.message(
                    "protocolError: guest exec frame payload (\(len) bytes) exceeds maximum "
                        + "\(maxFramePayloadBytes) bytes")
            case .eof:
                if timedOut.isSet { return 124 }
                throw MicropodError.message("guest exec connection closed before exit status was received")
            }
        }
    }

    private static func writeAll(fd: Int32, data: Data) -> Bool {
        data.withUnsafeBytes { raw -> Bool in
            guard let base = raw.baseAddress else { return true }
            var offset = 0
            while offset < raw.count {
                let n = Darwin.write(fd, base.advanced(by: offset), raw.count - offset)
                if n > 0 {
                    offset += n
                } else if n < 0 && errno == EINTR {
                    continue
                } else {
                    return false
                }
            }
            return true
        }
    }

    private static func readExact(fd: Int32, count: Int) -> Data? {
        if count == 0 { return Data() }
        var buf = Data(count: count)
        let ok = buf.withUnsafeMutableBytes { raw -> Bool in
            guard let base = raw.baseAddress else { return false }
            var offset = 0
            while offset < count {
                let n = Darwin.read(fd, base.advanced(by: offset), count - offset)
                if n > 0 {
                    offset += n
                } else if n < 0 && errno == EINTR {
                    continue
                } else {
                    return false
                }
            }
            return true
        }
        return ok ? buf : nil
    }

    static func readFrameResult(fd: Int32) -> FrameReadResult {
        guard let hdr = readExact(fd: fd, count: 5) else { return .eof }
        let type = hdr[0]
        let len = hdr.withUnsafeBytes { ptr -> UInt32 in
            var val: UInt32 = 0
            withUnsafeMutableBytes(of: &val) { dst in
                dst.copyBytes(from: UnsafeRawBufferPointer(rebasing: ptr[1..<5]))
            }
            return val.bigEndian
        }
        guard len <= maxFramePayloadBytes else { return .oversized(len) }
        guard let payload = readExact(fd: fd, count: Int(len)) else { return .eof }
        return .frame(type, payload)
    }
}

private final class AtomicFlag: @unchecked Sendable {
    private let lock = NSLock()
    private var flag = false
    var isSet: Bool { lock.withLock { flag } }
    func set() { lock.withLock { flag = true } }
}
