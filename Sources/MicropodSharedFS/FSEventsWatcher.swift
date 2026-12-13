import CoreServices
import Foundation

/// A single FSEvents notification preserving the kernel/user event flags and
/// monotonic event ID alongside the affected path.
public struct FSEvent: Sendable, Equatable {
    public let path: String
    public let flags: FSEventStreamEventFlags
    public let eventID: FSEventStreamEventId

    public init(path: String, flags: FSEventStreamEventFlags, eventID: FSEventStreamEventId) {
        self.path = path
        self.flags = flags
        self.eventID = eventID
    }

    /// True when FSEvents dropped events (user or kernel ring overflow).
    public var isDropped: Bool {
        let mask = FSEventStreamEventFlags(
            kFSEventStreamEventFlagUserDropped | kFSEventStreamEventFlagKernelDropped)
        return (flags & mask) != 0
    }

    /// True when the watched root itself (or an ancestor) was renamed/replaced.
    public var isRootChanged: Bool {
        (flags & FSEventStreamEventFlags(kFSEventStreamEventFlagRootChanged)) != 0
    }

    /// True when the watcher must rescan the entire watched root to re-establish coherence.
    public var requiresRootRescan: Bool {
        let mask = FSEventStreamEventFlags(
            kFSEventStreamEventFlagUserDropped
                | kFSEventStreamEventFlagKernelDropped
                | kFSEventStreamEventFlagRootChanged
                | kFSEventStreamEventFlagMount
                | kFSEventStreamEventFlagUnmount)
        return (flags & mask) != 0
    }

    /// True when the watcher must rescan at least the subtree rooted at `path`.
    public var requiresSubtreeRescan: Bool {
        requiresRootRescan
            || (flags & FSEventStreamEventFlags(kFSEventStreamEventFlagMustScanSubDirs)) != 0
    }
}

public enum FSEventsWatcherError: Error, Sendable, Equatable, CustomStringConvertible {
    case pathDoesNotExist(path: String)
    case streamCreationFailed(path: String)
    case streamStartFailed(path: String)

    public var description: String {
        switch self {
        case .pathDoesNotExist(let path):
            return "FSEvents watch path does not exist: \(path)"
        case .streamCreationFailed(let path):
            return "FSEventStreamCreate failed for \(path)"
        case .streamStartFailed(let path):
            return "FSEventStreamStart failed for \(path)"
        }
    }
}

/// Watches a directory tree via macOS FSEvents on a dedicated serial queue,
/// preserving event flags and event IDs and surfacing creation/start failures.
public final class FSEventsWatcher: @unchecked Sendable {
    public let watchedPath: String
    private let lock = NSLock()
    private let queue: DispatchQueue
    private var stream: FSEventStreamRef?
    private var contextPtr: UnsafeMutablePointer<FSEventStreamContext>?
    private var holder: Unmanaged<ContextHolder>?
    private var started = false
    private let state: ContextHolder

    public var isRunning: Bool {
        lock.lock()
        defer { lock.unlock() }
        return started && stream != nil
    }

    public var lastEventID: FSEventStreamEventId {
        state.latestEventID()
    }

    public init(
        path: URL,
        latency: CFTimeInterval = 0.1,
        onEvents: @escaping @Sendable ([FSEvent]) -> Void
    ) throws {
        let canonical = path.resolvingSymlinksInPath().standardizedFileURL
        guard FileManager.default.fileExists(atPath: canonical.path) else {
            throw FSEventsWatcherError.pathDoesNotExist(path: canonical.path)
        }
        self.watchedPath = canonical.path
        self.queue = DispatchQueue(
            label: "com.skunkworq.micropod.sharedfs.fsevents.\(UUID().uuidString)",
            qos: .utility)

        let contextHolder = ContextHolder(callback: onEvents)
        self.state = contextHolder
        let retainedHolder = Unmanaged.passRetained(contextHolder)

        let ptr = UnsafeMutablePointer<FSEventStreamContext>.allocate(capacity: 1)
        ptr.initialize(
            to: FSEventStreamContext(
                version: 0,
                info: retainedHolder.toOpaque(),
                retain: nil,
                release: nil,
                copyDescription: nil))

        let paths = [canonical.path] as CFArray
        let flags: FSEventStreamCreateFlags = UInt32(
            kFSEventStreamCreateFlagFileEvents
                | kFSEventStreamCreateFlagNoDefer
                | kFSEventStreamCreateFlagUseCFTypes
                | kFSEventStreamCreateFlagWatchRoot)

        let callback: FSEventStreamCallback = { _, info, count, eventPaths, eventFlags, eventIds in
            guard let info, count > 0 else { return }
            let holder = Unmanaged<ContextHolder>.fromOpaque(info).takeUnretainedValue()
            let cfArray = unsafeBitCast(eventPaths, to: CFArray.self)
            let flagsBuffer = UnsafeBufferPointer(start: eventFlags, count: count)
            let idsBuffer = UnsafeBufferPointer(start: eventIds, count: count)
            var events: [FSEvent] = []
            events.reserveCapacity(count)
            var maxID: FSEventStreamEventId = 0
            for i in 0..<count {
                guard let cfStr = CFArrayGetValueAtIndex(cfArray, i) else { continue }
                let str = unsafeBitCast(cfStr, to: CFString.self) as String
                let flag = flagsBuffer[i]
                let eventID = idsBuffer[i]
                if eventID > maxID { maxID = eventID }
                events.append(FSEvent(path: str, flags: flag, eventID: eventID))
            }
            if maxID > 0 {
                holder.recordEventID(maxID)
            }
            if !events.isEmpty {
                holder.callback(events)
            }
        }

        guard
            let stream = FSEventStreamCreate(
                kCFAllocatorDefault,
                callback,
                ptr,
                paths,
                FSEventStreamEventId(kFSEventStreamEventIdSinceNow),
                latency,
                flags)
        else {
            ptr.deinitialize(count: 1)
            ptr.deallocate()
            retainedHolder.release()
            throw FSEventsWatcherError.streamCreationFailed(path: canonical.path)
        }

        self.stream = stream
        self.contextPtr = ptr
        self.holder = retainedHolder
        FSEventStreamSetDispatchQueue(stream, queue)
    }

    public convenience init(
        path: URL,
        latency: CFTimeInterval = 0.1,
        onChange: @escaping @Sendable ([String]) -> Void
    ) throws {
        try self.init(path: path, latency: latency) { events in
            onChange(events.map(\.path))
        }
    }

    private final class ContextHolder {
        let callback: @Sendable ([FSEvent]) -> Void
        private let idLock = NSLock()
        private var lastID: FSEventStreamEventId = 0

        init(callback: @escaping @Sendable ([FSEvent]) -> Void) {
            self.callback = callback
        }

        func recordEventID(_ id: FSEventStreamEventId) {
            idLock.lock()
            if id > lastID { lastID = id }
            idLock.unlock()
        }

        func latestEventID() -> FSEventStreamEventId {
            idLock.lock()
            defer { idLock.unlock() }
            return lastID
        }
    }

    public func start() throws {
        lock.lock()
        defer { lock.unlock() }
        guard let stream else {
            throw FSEventsWatcherError.streamStartFailed(path: watchedPath)
        }
        guard !started else { return }
        guard FSEventStreamStart(stream) else {
            throw FSEventsWatcherError.streamStartFailed(path: watchedPath)
        }
        started = true
    }

    /// Flushes pending events synchronously on the stream when running.
    public func flushSync() {
        lock.lock()
        let activeStream = started ? stream : nil
        lock.unlock()
        if let activeStream {
            FSEventStreamFlushSync(activeStream)
        }
    }

    public func stop() {
        lock.lock()
        guard let stream else {
            lock.unlock()
            return
        }
        let wasStarted = started
        self.stream = nil
        self.started = false
        let ptr = self.contextPtr
        self.contextPtr = nil
        let retained = self.holder
        self.holder = nil
        lock.unlock()

        if wasStarted {
            FSEventStreamStop(stream)
        }
        FSEventStreamInvalidate(stream)
        FSEventStreamRelease(stream)
        if let ptr {
            ptr.deinitialize(count: 1)
            ptr.deallocate()
        }
        retained?.release()
    }

    deinit { stop() }
}
