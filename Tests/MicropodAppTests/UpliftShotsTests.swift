import AppKit
import MicropodCore
import SwiftUI
import XCTest

@testable import MicropodApp
@testable import MicropodRuntime

/// Pictures of the app's own windows, drawn off screen with stand-in data.
/// Skipped unless MICROPOD_SHOTS_OUT names a directory.
@MainActor
final class UpliftShotsTests: XCTestCase {
    private var out = URL(fileURLWithPath: "/tmp")

    override func setUp() async throws {
        guard let path = ProcessInfo.processInfo.environment["MICROPOD_SHOTS_OUT"], !path.isEmpty else {
            throw XCTSkip("set MICROPOD_SHOTS_OUT to a directory")
        }
        out = URL(fileURLWithPath: path, isDirectory: true)
        try FileManager.default.createDirectory(at: out, withIntermediateDirectories: true)
        UserDefaults.standard.register(defaults: ["onboardingComplete": true])
        _ = NSApplication.shared
        NSApp.setActivationPolicy(.prohibited)
    }

    private final class OffscreenWindow: NSWindow {
        override func constrainFrameRect(_ frameRect: NSRect, to screen: NSScreen?) -> NSRect { frameRect }
        override var canBecomeKey: Bool { false }
        override var canBecomeMain: Bool { false }
    }

    // MARK: Main window

    func testMainWindow() throws {
        for scheme in [ColorScheme.light, .dark] {
            let store = desktopStore()
            let window = host(MainPanelView(store: store), scheme: scheme, size: NSSize(width: 1280, height: 820))
            defer { window.orderOut(nil) }
            spin(1.0)
            store.stopPollers()
            for tab in AppStore.ActiveTab.allCases {
                store.activeTab = tab
                spin(0.5)
                try fill(store)
                spin(0.5)
                try save(window, "main-\(tab.rawValue)-\(name(scheme))")
            }
            store.activeTab = .containers
            store.selectedContainerID = "shop-api"
            spin(0.4)
            try fill(store)
            spin(0.6)
            try save(window, "main-container-detail-\(name(scheme))")
            store.selectedContainerID = nil
            store.activeTab = .dashboard
            store.showCommandPalette = true
            spin(0.7)
            try save(window, "main-palette-\(name(scheme))")
        }
    }

    func testNarrowWindow() throws {
        let store = desktopStore()
        let window = host(MainPanelView(store: store), scheme: .dark, size: NSSize(width: 860, height: 700))
        defer { window.orderOut(nil) }
        spin(1.0)
        store.stopPollers()
        for tab in [AppStore.ActiveTab.dashboard, .workloads, .rig, .cache] {
            store.activeTab = tab
            spin(0.5)
            try fill(store)
            spin(0.5)
            try save(window, "narrow-\(tab.rawValue)-dark")
        }
    }

    func testEmptyWindow() throws {
        let store = desktopStore()
        let window = host(MainPanelView(store: store), scheme: .dark, size: NSSize(width: 1280, height: 820))
        defer { window.orderOut(nil) }
        spin(1.0)
        store.stopPollers()
        for tab in [AppStore.ActiveTab.dashboard, .containers, .images] {
            store.activeTab = tab
            spin(0.8)
            try save(window, "empty-\(tab.rawValue)-dark")
        }
    }

    func testSheets() throws {
        for scheme in [ColorScheme.light, .dark] {
            let store = desktopStore()
            try fill(store)
            try capture(
                RunContainerSheet(store: store, initialImage: "ghcr.io/acme/shop-api:dev"), scheme,
                width: 600, name: "sheet-run", seconds: 0.6)
            store.showCommandPalette = true
            try capture(
                CommandPaletteView(store: store).frame(width: 900, height: 600).background(Tokens.Palette.canvas), scheme,
                width: 900, name: "palette", seconds: 0.8)
            for (part, view) in [
                ("storage", AnyView(StorageView(store: store))), ("accelerate", AnyView(AccelerateView(store: store))),
                ("cache", AnyView(CacheView(store: store))),
            ] {
                try capture(
                    view.frame(width: 1080, height: 1500), scheme, width: 1080, name: "alone-\(part)", seconds: 1.0,
                    refill: { try self.fill(store) })
            }
            try capture(OnboardingTourView(store: store), scheme, width: nil, name: "sheet-start", seconds: 0.6)
            try capture(
                ContainerLogsView(store: store, containerID: "shop-api", previewLines: logLines())
                    .frame(width: 900, height: 420).background(Tokens.Palette.canvas),
                scheme, width: 900, name: "logs", seconds: 0.3)
        }
    }

    // MARK: Menu bar

    func testMenuBarPanel() throws {
        for scheme in [ColorScheme.light, .dark] {
            let rig = desktopStore()
            try fill(rig)
            try capture(
                MenuBarPanelView(store: rig, activateRuntimeObservation: false), scheme, width: nil,
                name: "panel-machine", seconds: 0.5)

            let busy = desktopStore()
            try fill(busy, busy: true)
            try capture(
                MenuBarPanelView(store: busy, activateRuntimeObservation: false), scheme, width: nil,
                name: "panel-busy", seconds: 0.5)

            let stopped = desktopStore()
            var status = try RigFixture.machineStatus()
            status.phase = "stopped"
            status.readiness = "stopped"
            status.supervisorAlive = false
            status.stoppedOnRequest = true
            stopped.hvfMachine.applyForPreview(status, defaultRuntime: "hvf")
            try capture(
                MenuBarPanelView(store: stopped, activateRuntimeObservation: false), scheme, width: nil,
                name: "panel-stopped", seconds: 0.5)

            let apple = AppStore(
                dependencies: AppDependencies(client: AppTestCLI.makeFailing()),
                machineClient: FakeMachineControl(), appleRuntimeEnabled: true, role: .desktop,
                rigReader: FakeRigReader())
            applyWorkloads(apple)
            var system = Micropod_V1_SystemStatus()
            system.status = "running"
            apple.clientAvailable = true
            apple.systemStatus = system
            try capture(
                MenuBarPanelView(store: apple, activateRuntimeObservation: false), scheme, width: nil,
                name: "panel-desktop", seconds: 0.5)
        }
    }

    func testMenuBarIcons() throws {
        let states: [(RigIndicator, MenuBarLevels, String?)] = [
            (.running, levels(0.45, 0.6, 0.3), "7"),
            (.idle, levels(0.05, 0.2, 0.3), nil),
            (.busy, levels(0.96, 0.92, 0.5), "12"),
            (.unhealthy, levels(0.3, 0.5, 0.95), "3"),
            (.stopped, .unknown, nil),
        ]
        let bars: [(String, NSColor, NSAppearance.Name)] = [
            ("light", NSColor(white: 0.93, alpha: 1), .aqua),
            ("dark", NSColor(white: 0.12, alpha: 1), .darkAqua),
            ("blue", NSColor(red: 0.16, green: 0.36, blue: 0.72, alpha: 1), .darkAqua),
            ("sand", NSColor(red: 0.86, green: 0.72, blue: 0.5, alpha: 1), .aqua),
        ]
        let cell = NSSize(width: 64, height: 28)
        let scale: CGFloat = 4
        let size = NSSize(width: cell.width * CGFloat(states.count), height: cell.height * CGFloat(bars.count))
        let rep = try bitmap(size, scale: scale)
        NSGraphicsContext.saveGraphicsState()
        NSGraphicsContext.current = NSGraphicsContext(bitmapImageRep: rep)
        for (row, bar) in bars.enumerated() {
            NSAppearance(named: bar.2)!.performAsCurrentDrawingAppearance {
                let y = size.height - CGFloat(row + 1) * cell.height
                bar.1.setFill()
                NSRect(x: 0, y: y, width: size.width, height: cell.height).fill()
                for (column, state) in states.enumerated() {
                    let image = MenuBarImages.mark(state.0, levels: state.1, badge: state.2)
                    image.draw(
                        in: NSRect(
                            x: CGFloat(column) * cell.width + (cell.width - image.size.width) / 2,
                            y: y + (cell.height - image.size.height) / 2,
                            width: image.size.width, height: image.size.height))
                }
            }
        }
        NSGraphicsContext.restoreGraphicsState()
        try write(rep, "menubar-icons")
    }

    private func levels(_ cpu: Double, _ memory: Double, _ disk: Double) -> MenuBarLevels {
        var levels = MenuBarLevels()
        levels.cpu = .init(cpu)
        levels.memory = .init(memory)
        levels.disk = .init(disk)
        return levels
    }

    // MARK: Stand-in data

    private func desktopStore() -> AppStore {
        AppStore(
            dependencies: AppDependencies(client: AppTestCLI.makeFailing()),
            machineClient: FakeMachineControl(), hvfCacheClient: StandInCaches(status: cacheStatus()),
            appleRuntimeEnabled: false, role: .desktop, rigReader: FakeRigReader())
    }

    private func ago(_ seconds: Double) -> String {
        ISO8601DateFormatter().string(from: Date().addingTimeInterval(-seconds))
    }

    private struct Pod {
        let id: String
        let image: String
        let state: String
        let age: Double
        let cpu: Double
        let memory: UInt64
        let port: UInt32?
        let project: String?
    }

    private let pods = [
        Pod(id: "shop-api", image: "ghcr.io/acme/shop-api:dev", state: "running", age: 8_040, cpu: 38, memory: 412 << 20, port: 8080, project: "shop"),
        Pod(id: "shop-db", image: "postgres:17-alpine", state: "running", age: 8_050, cpu: 6, memory: 186 << 20, port: 5432, project: "shop"),
        Pod(id: "shop-cache", image: "valkey/valkey:8-alpine", state: "running", age: 8_052, cpu: 1.4, memory: 24 << 20, port: 6379, project: "shop"),
        Pod(id: "agent-run-31", image: "ghcr.io/acme/agent:latest", state: "running", age: 214, cpu: 74, memory: 1_340 << 20, port: nil, project: nil),
        Pod(id: "devbox", image: "ubuntu:26.04", state: "running", age: 172_800, cpu: 0.4, memory: 640 << 20, port: nil, project: nil),
        Pod(id: "shop-migrate", image: "ghcr.io/acme/shop-api:dev", state: "exited", age: 8_046, cpu: 0, memory: 0, port: nil, project: "shop"),
    ]

    private func applyWorkloads(_ store: AppStore) {
        store.containers = pods.map { pod in
            Micropod_V1_Container.with {
                $0.id = pod.id
                $0.image = pod.image
                $0.state = pod.state
                $0.createdAt = ago(pod.age)
                $0.platform = "linux/arm64"
                $0.runtime = "hvf"
                $0.networks = [pod.project.map { "\($0)_default" } ?? "bridge"]
                $0.ipv4Address = pod.state == "running" ? "10.88.0.\(pod.id.count + 4)" : ""
                $0.resources.cpus = 2
                $0.resources.memoryBytes = 2 << 30
                $0.env = ["PORT=8080", "LOG_LEVEL=info"]
                if let port = pod.port {
                    $0.publishedPorts = [
                        .with {
                            $0.hostPort = port
                            $0.containerPort = port
                            $0.protocol = "tcp"
                            $0.hostIp = "127.0.0.1"
                        }
                    ]
                }
                if let project = pod.project { $0.labels = ["com.docker.compose.project": project] }
            }
        }
        store.applyForPreview(
            stats: .with {
                $0.sampledAt = ago(1)
                $0.containers = pods.filter { $0.state == "running" }.map { pod in
                    .with {
                        $0.id = pod.id
                        $0.cpuPercent = pod.cpu
                        $0.memoryUsedBytes = pod.memory
                        $0.memoryLimitBytes = 2 << 30
                        $0.pids = 12
                        $0.networkRxBytes = 48 << 20
                        $0.networkTxBytes = 31 << 20
                    }
                }
            },
            diskBytes: Dictionary(uniqueKeysWithValues: pods.map { ($0.id, $0.memory * 2) }))
        store.machines = [
            MachineEntry(
                name: "ci-k3s", created: ago(90_000), ip: "192.168.64.9", cpus: 4, memoryBytes: 8 << 30,
                diskBytes: 64 << 30, state: "running", defaultMachine: true),
            MachineEntry(
                name: "ubuntu-arm", created: ago(900_000), cpus: 2, memoryBytes: 4 << 30, diskBytes: 32 << 30,
                state: "stopped"),
        ]
        if store.activity.isEmpty {
            store.recordActivity("runtime", "Machine started in 1.8 s", level: .success)
            store.recordActivity("compose", "Project shop is up, 3 containers", level: .success)
            store.recordActivity("images", "Pulled valkey/valkey:8-alpine", level: .info)
            store.recordActivity("containers", "Started agent-run-31", level: .info)
        }
    }

    private func fill(_ store: AppStore, busy: Bool = false) throws {
        var machine = try RigFixture.machineStatus()
        machine.phase = "running"
        machine.readiness = "running"
        machine.payloadVersion = "0.24.19"
        machine.containersRunning = 5
        machine.containersTotal = 6
        var capacity = try RigFixture.capacity()
        capacity.sampledUnixMs = Int64(Date().timeIntervalSince1970 * 1000)
        capacity.cpus = 12
        capacity.memoryBytes = 24 << 30
        capacity.usage.cpuBusyFraction = busy ? 0.97 : 0.31
        capacity.usage.cpuBusyCpus = busy ? 11.6 : 3.7
        capacity.usage.load1 = busy ? 22.4 : 3.1
        capacity.usage.memoryUsedBytes = busy ? 23 << 30 : 9 << 30
        capacity.usage.memoryAvailableBytes = busy ? 1 << 30 : 15 << 30
        capacity.containers.running = 5
        capacity.containers.total = 6
        capacity.headroom.containers = busy ? 0 : 28
        capacity.headroom.limitedBy = "memory"
        capacity.headroom.underPressure = busy
        capacity.headroom.reasons = busy ? ["memory pressure is high"] : []
        capacity.host.memoryPressure = busy ? "warning" : "normal"
        store.hvfMachine.applyForPreview(machine, defaultRuntime: "hvf", capacity: capacity)

        applyWorkloads(store)
        store.clientAvailable = true
        store.systemStatus = .with { $0.status = "running" }
        store.lastRefreshError = nil
        let images: [(String, UInt64, Double)] = [
            ("ghcr.io/acme/shop-api:dev", UInt64(184_000_000), 3_600.0),
            ("ghcr.io/acme/agent:latest", 912_000_000, 40_000),
            ("postgres:17-alpine", 98_000_000, 700_000),
            ("valkey/valkey:8-alpine", 41_000_000, 720_000),
            ("node:26-alpine", 156_000_000, 1_300_000),
            ("ubuntu:26.04", 78_000_000, 2_600_000),
        ]
        store.images = images.enumerated().map { index, entry in
            .with {
                $0.id = "sha256:" + String(repeating: "\(index + 1)a4f", count: 16)
                $0.digest = $0.id
                $0.names = [entry.0]
                $0.sizeBytes = entry.1
                $0.createdAt = ago(entry.2)
                $0.runtime = "hvf"
            }
        }
        let volumes: [(String, UInt64)] = [("shop_pgdata", 3 << 30), ("shop_uploads", 640 << 20), ("devbox-home", 11 << 30)]
        store.volumes = volumes.map { entry in
            .with {
                $0.id = entry.0
                $0.driver = "local"
                $0.format = "ext4"
                $0.sizeBytes = 64 << 30
                $0.allocatedBytes = entry.1
                $0.createdAt = ago(400_000)
            }
        }
        let networks: [(String, String, Bool)] = [("bridge", "10.88.0", true), ("shop_default", "10.89.1", false)]
        store.networks = networks.map { entry in
            .with {
                $0.id = entry.0
                $0.plugin = "bridge"
                $0.mode = "nat"
                $0.ipv4Gateway = entry.1 + ".1"
                $0.ipv4Subnet = entry.1 + ".0/24"
                $0.builtin = entry.2
                $0.createdAt = ago(400_000)
            }
        }
        store.registries = [
            .with {
                $0.server = "ghcr.io"
                $0.username = "acme-dev"
                $0.scheme = "https"
            },
            .with {
                $0.server = "docker.io"
                $0.username = "acme"
                $0.scheme = "https"
            },
        ]
        store.diskUsage = .with {
            $0.containers = .with {
                $0.total = 6
                $0.active = 5
                $0.sizeBytes = 5 << 30
                $0.reclaimableBytes = 220 << 20
            }
            $0.images = .with {
                $0.total = 6
                $0.active = 5
                $0.sizeBytes = 1_469_000_000
                $0.reclaimableBytes = 156_000_000
            }
            $0.volumes = .with {
                $0.total = 3
                $0.active = 2
                $0.sizeBytes = 15 << 30
                $0.reclaimableBytes = 0
            }
            $0.totalReclaimableBytes = 387_000_000
        }
        store.applyForPreview(statsHistory: history())
        store.hvfCache.applyForPreview(cacheStatus())

        let now = Date()
        let rigContainers = pods.map { pod in
            RigContainer(
                id: pod.id, name: pod.id, image: pod.image, state: pod.state,
                status: pod.state == "running" ? "Up 2 hours" : "Exited (0) 2 hours ago",
                created: Int64(now.timeIntervalSince1970 - pod.age),
                labels: pod.project.map { ["com.docker.compose.project": $0] } ?? [:])
        }
        let report = try JSONDecoder().decode(HVFRecommendationsReport.self, from: Data(recommendations.utf8))
        store.rig.applyForPreview(
            record: try RigFixture.record(), containers: rigContainers, capacity: capacity,
            version: try RigFixture.version(), metrics: try RigFixture.metrics(), caches: try RigFixture.caches(),
            update: try RigFixture.updateStatus(), diskUsage: try RigFixture.diskUsage(),
            usage: Dictionary(
                uniqueKeysWithValues: pods.filter { $0.state == "running" }.map {
                    ($0.id, RigContainerUsage(cores: $0.cpu / 100, memoryBytes: $0.memory, sampledAt: now))
                }),
            activity: [
                RigActivity(at: now.addingTimeInterval(-214), level: .info, category: "containers", message: "agent-run-31 started"),
                RigActivity(at: now.addingTimeInterval(-3600), level: .success, category: "containers", message: "shop is up, 3 containers"),
            ],
            sizing: RigSizingFixture.report(), recommendations: report)
    }

    private func history() -> [ResourceSample] {
        let now = Date()
        return (0..<60).map { index in
            let t = Double(index)
            let cpu = 32 + 16 * sin(t / 5) + 9 * sin(t / 2.1) + (index > 40 && index < 46 ? 24 : 0)
            let memory = 7.8 + 0.9 * sin(t / 9) + t / 60
            return ResourceSample(
                timestamp: now.addingTimeInterval((t - 59) * 15), cpuPercent: cpu,
                memoryUsedBytes: UInt64(memory * 1_073_741_824), memoryLimitBytes: 24 << 30,
                networkRxRate: 6_000_000 + 4_000_000 * (1 + sin(t / 4)),
                networkTxRate: 2_000_000 + 1_500_000 * (1 + cos(t / 3)))
        }
    }

    private nonisolated func cacheStatus() -> Micropod_V1_CacheStatus {
        let now = Int64(Date().timeIntervalSince1970)
        let rows: [(String, String, String, UInt64, Int64)] = [
            ("acme-shop", "go", "gobuild", 9 << 30, 300), ("acme-shop", "go", "gomod", 3 << 30, 300),
            ("acme-web", "node", "pnpm", 6 << 30, 5_400), ("acme-web", "node", "turbo", 2 << 30, 5_400),
            ("acme-agent", "python", "uv", 1_800 << 20, 86_400), ("acme-vmm", "rust", "sccache", 5 << 30, 200_000),
        ]
        return .with {
            $0.root = "/cache"
            $0.mountPoint = "/cache"
            $0.policy = .with {
                $0.version = 1
                $0.mode = "auto"
                $0.defaultScope = "repo"
                $0.tools = ["go", "node", "python", "rust"]
                $0.sharedL0 = true
                $0.maxBytes = 60 << 30
                $0.maxAgeDays = 14
                $0.minFreeBytes = 10 << 30
            }
            $0.units = rows.map { row in
                .with {
                    $0.scope = row.0
                    $0.kind = row.1
                    $0.unit = row.2
                    $0.layer = "l1"
                    $0.path = "/cache/\(row.0)/\(row.2)"
                    $0.bytes = row.3
                    $0.logicalBytes = row.3 * 3
                    $0.files = 12_400
                    $0.lastUsedUnix = now - row.4
                    $0.inUse = row.0 == "acme-shop"
                }
            }
            $0.totals = .with {
                $0.totalBytes = rows.reduce(0) { $0 + $1.3 }
                $0.logicalBytes = $0.totalBytes * 3
                $0.totalFiles = 74_400
                $0.scopeCount = 4
                $0.unitCount = Int32(rows.count)
                $0.inUseCount = 2
                $0.l1Bytes = $0.totalBytes
            }
            $0.budget = .with {
                $0.maxBytes = 60 << 30
                $0.minFreeBytes = 10 << 30
                $0.maxAgeDays = 14
                $0.utilizationPct = 44
            }
            $0.cacheDisk = .with {
                $0.state = "mounted"
                $0.mounted = true
                $0.device = "/dev/vdb"
                $0.sizeBytes = 96 << 30
                $0.freeBytes = 68 << 30
            }
            $0.metrics = .with {
                $0.attach = ["gobuild": 212, "gomod": 212, "pnpm": 96, "uv": 41]
                $0.skip = ["user-mount": 4]
            }
        }
    }

    private let recommendations = """
        {"generated_at": "2026-12-23T04:00:00Z", "score": 82,
         "active_accelerators": [
          {"id": "sealed-go", "title": "Sealed Go build store", "status": "active", "detail": "modules mode"},
          {"id": "service-tmpfs", "title": "Service data in memory", "status": "active", "detail": "8 GiB pool"}],
         "recommendations": [
          {"id": "align-versions-node", "category": "toolchains", "impact": "medium",
           "title": "Use one Node.js version", "summary": "2 Node.js versions are in use.",
           "current": "2 versions (26-alpine, 24-alpine)", "recommended": "Move projects to node:26-alpine",
           "evidence": ["26-alpine (4)", "24-alpine (1)"], "affected": ["26-alpine", "24-alpine"]},
          {"id": "volume-reuse", "category": "storage", "impact": "high",
           "title": "Remove 6 unused volumes", "summary": "No container has used them for 3 days.",
           "current": "3.1 GB cached", "recommended": "Prune unused volumes",
           "evidence": ["6 volumes"], "affected": ["shop_old"]}],
         "version_groups": [
          {"ecosystem": "node", "dominant_version": "26-alpine", "fragmented": true,
           "versions": [{"version": "26-alpine", "count": 4, "images": ["node:26-alpine"]},
                        {"version": "24-alpine", "count": 1, "images": ["node:24-alpine"]}]}]}
        """

    private func logLines() -> [LogLine] {
        let base = Date().addingTimeInterval(-40)
        return [
            "[info]  shop-api starting (linux/arm64)", "[info]  connected to postgres at shop-db:5432",
            "[info]  listening on 0.0.0.0:8080", "[info]  GET /v1/products 200 4ms",
            "[warn]  slow query: 212ms SELECT * FROM orders", "[info]  GET /v1/cart 200 3ms",
            "[err]   level=error payment webhook failed: timeout after 3000ms", "[info]  retrying webhook, attempt 2",
            "[info]  webhook delivered in 180ms",
        ].enumerated().map { LogLine(text: $1, timestamp: base.addingTimeInterval(Double($0) * 3)) }
    }

    // MARK: Drawing

    private func name(_ scheme: ColorScheme) -> String { scheme == .dark ? "dark" : "light" }

    private func spin(_ seconds: Double) { RunLoop.main.run(until: Date().addingTimeInterval(seconds)) }

    private func host<V: View>(_ view: V, scheme: ColorScheme, size: NSSize) -> NSWindow {
        let window = OffscreenWindow(
            contentRect: NSRect(origin: NSPoint(x: -20_000, y: -20_000), size: size),
            styleMask: [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView], backing: .buffered,
            defer: false)
        window.isReleasedWhenClosed = false
        window.appearance = NSAppearance(named: scheme == .dark ? .darkAqua : .aqua)
        window.title = "Micropod"
        let hosting = NSHostingView(rootView: view)
        hosting.sceneBridgingOptions = [.toolbars, .title]
        window.contentView = hosting
        window.setContentSize(size)
        window.setFrameOrigin(NSPoint(x: -20_000, y: -20_000))
        window.orderBack(nil)
        window.layoutIfNeeded()
        return window
    }

    private func save(_ window: NSWindow, _ name: String) throws {
        window.layoutIfNeeded()
        let view = try XCTUnwrap(window.contentView?.superview ?? window.contentView)
        let rep = try bitmap(view.bounds.size, scale: 2)
        view.cacheDisplay(in: view.bounds, to: rep)
        try write(rep, name)
        if ["recommendations", "cache", "storage", "palette", "dashboard"].contains(where: { name.contains($0) }) {
            print("tree \(name)")
            if name == "main-storage-light" || name == "main-dashboard-light" {
                var lines: [String] = []
                if let layer = view.layer { dump(layer, 0, &lines) }
                try lines.joined(separator: "\n").write(
                    to: out.appendingPathComponent("\(name).txt"), atomically: true, encoding: .utf8)
            }
            try layered(view, "\(name)-layers")
        }
    }

    private func dump(_ layer: CALayer, _ depth: Int, _ lines: inout [String]) {
        guard depth < 40, lines.count < 6000 else { return }
        let owner = layer.delegate.map { String(describing: type(of: $0)).prefix(70) } ?? "-"
        let contents = layer.contents.map { String(describing: CFCopyTypeIDDescription(CFGetTypeID($0 as CFTypeRef))) } ?? "-"
        lines.append(
            String(repeating: " ", count: depth)
                + "\(type(of: layer)) \(owner) f=\(layer.frame.integral) o=\(layer.opacity) hid=\(layer.isHidden) opaque=\(layer.isOpaque) bg=\(layer.backgroundColor.map { "\($0.components ?? [])" } ?? "-") c=\(contents) comp=\(layer.compositingFilter.map { "\($0)" } ?? "-") fil=\(layer.filters?.count ?? 0) mask=\(layer.mask != nil)")
        for sub in layer.sublayers ?? [] { dump(sub, depth + 1, &lines) }
    }

    private func layered(_ view: NSView, _ name: String) throws {
        let rep = try bitmap(view.bounds.size, scale: 2)
        let context = try XCTUnwrap(NSGraphicsContext(bitmapImageRep: rep)).cgContext
        let layer = try XCTUnwrap(view.layer)
        if view.isFlipped {
            context.translateBy(x: 0, y: view.bounds.height)
            context.scaleBy(x: 1, y: -1)
        }
        layer.render(in: context)
        try write(rep, name)
    }

    private func capture<V: View>(_ view: V, _ scheme: ColorScheme, width: CGFloat?, name: String, seconds: Double, refill: () throws -> Void = {}) throws {
        let hosting = NSHostingView(rootView: view)
        let window = OffscreenWindow(
            contentRect: NSRect(x: -20_000, y: -20_000, width: width ?? 400, height: 640), styleMask: [.borderless],
            backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.appearance = NSAppearance(named: scheme == .dark ? .darkAqua : .aqua)
        window.backgroundColor = .windowBackgroundColor
        window.contentView = hosting
        window.orderBack(nil)
        defer { window.orderOut(nil) }
        spin(seconds)
        try refill()
        spin(0.2)
        let fit = hosting.fittingSize
        let size = NSSize(width: width ?? max(fit.width, 200), height: max(fit.height, 100))
        window.setContentSize(size)
        spin(0.3)
        hosting.layoutSubtreeIfNeeded()
        let rep = try bitmap(hosting.bounds.size, scale: 2)
        hosting.cacheDisplay(in: hosting.bounds, to: rep)
        try write(rep, "\(name)-\(self.name(scheme))")
        if name == "sheet-start" { try layered(hosting, "\(name)-\(self.name(scheme))-layers") }
    }

    private func bitmap(_ size: NSSize, scale: CGFloat) throws -> NSBitmapImageRep {
        let rep = try XCTUnwrap(
            NSBitmapImageRep(
                bitmapDataPlanes: nil, pixelsWide: Int((size.width * scale).rounded(.up)),
                pixelsHigh: Int((size.height * scale).rounded(.up)), bitsPerSample: 8, samplesPerPixel: 4,
                hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB, bytesPerRow: 0, bitsPerPixel: 0))
        rep.size = size
        return rep
    }

    private func write(_ rep: NSBitmapImageRep, _ name: String) throws {
        let png = try XCTUnwrap(rep.representation(using: .png, properties: [:]))
        try png.write(to: out.appendingPathComponent("\(name).png"))
        print("shot \(name) \(rep.pixelsWide)x\(rep.pixelsHigh) \(png.count)")
    }
}

private struct StandInCaches: HVFCacheControlling {
    let status: Micropod_V1_CacheStatus

    private func unavailable() -> LocalAPI.RemoteError {
        LocalAPI.RemoteError(code: "unavailable", message: "not available in a picture")
    }

    func status(includeStats: Bool) async throws -> Micropod_V1_CacheStatus { status }
    func listUnits(scope: String, layer: String, tool: String) async throws -> Micropod_V1_ListCacheUnitsResponse {
        .with { $0.units = status.units }
    }
    func policy() async throws -> Micropod_V1_CachePolicy { status.policy }
    func dedupe(buckets: Int) async throws -> Micropod_V1_CacheDedupeSample { throw unavailable() }
    func prune(_ request: Micropod_V1_PruneCachesRequest) async throws -> Micropod_V1_PruneCachesResponse {
        throw unavailable()
    }
    func trim(_ request: Micropod_V1_TrimCachesRequest) async throws -> Micropod_V1_PruneCachesResponse {
        throw unavailable()
    }
    func updatePolicy(_ request: Micropod_V1_SetCachePolicyRequest) async throws -> Micropod_V1_SetCachePolicyResponse {
        throw unavailable()
    }
    func explain(container: String) async throws -> Micropod_V1_ContainerCacheExplain { throw unavailable() }
}
