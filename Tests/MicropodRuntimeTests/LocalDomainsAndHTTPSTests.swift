import Darwin
import Foundation
import Security
import XCTest

@testable import MicropodCore
@testable import MicropodRuntime

/// Tiny local TCP backend supporting HTTP/1.1 GET responses and `Upgrade: websocket` echo streaming.
private final class MockHTTPAndWSBackend: @unchecked Sendable {
    private let listenFD: Int32
    let port: UInt16
    private let lock = NSLock()
    private var stopped = false

    init() throws {
        let fd = Darwin.socket(AF_INET, SOCK_STREAM, 0)
        guard fd >= 0 else {
            throw MicropodError.message("socket failed: \(String(cString: strerror(errno)))")
        }
        var reuse: Int32 = 1
        _ = setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &reuse, socklen_t(MemoryLayout<Int32>.size))

        var addr = sockaddr_in()
        addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_port = 0
        inet_pton(AF_INET, "127.0.0.1", &addr.sin_addr)

        let bound = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                Darwin.bind(fd, sa, socklen_t(MemoryLayout<sockaddr_in>.size))
            }
        }
        guard bound == 0, Darwin.listen(fd, 16) == 0 else {
            let code = errno
            Darwin.close(fd)
            throw MicropodError.message("bind/listen failed: \(String(cString: strerror(code)))")
        }
        var actual = sockaddr_in()
        var len = socklen_t(MemoryLayout<sockaddr_in>.size)
        _ = withUnsafeMutablePointer(to: &actual) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                getsockname(fd, sa, &len)
            }
        }
        self.listenFD = fd
        self.port = UInt16(bigEndian: actual.sin_port)

        DispatchQueue.global(qos: .userInitiated).async { [weak self] in
            self?.acceptLoop()
        }
    }

    func stop() {
        lock.withLock { stopped = true }
        Darwin.shutdown(listenFD, SHUT_RDWR)
        Darwin.close(listenFD)
    }

    private func isStopped() -> Bool {
        lock.withLock { stopped }
    }

    private func acceptLoop() {
        while !isStopped() {
            let clientFD = Darwin.accept(listenFD, nil, nil)
            if clientFD < 0 { break }
            DispatchQueue.global(qos: .userInitiated).async {
                Self.handleClient(clientFD)
            }
        }
    }

    private static func handleClient(_ fd: Int32) {
        defer { Darwin.close(fd) }
        var tv = timeval(tv_sec: 3, tv_usec: 0)
        _ = setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, socklen_t(MemoryLayout<timeval>.size))

        var buf = [UInt8](repeating: 0, count: 4096)
        let n = Darwin.read(fd, &buf, buf.count)
        guard n > 0 else { return }
        let req = String(decoding: buf[0..<n], as: UTF8.self)
        let lines = req.components(separatedBy: "\r\n")
        let requestLine = lines.first ?? ""
        let hostLine = lines.first(where: { $0.lowercased().hasPrefix("host:") }) ?? "Host: unknown"

        if req.lowercased().contains("upgrade: websocket") {
            let switching =
                "HTTP/1.1 101 Switching Protocols\r\n"
                + "Upgrade: websocket\r\n"
                + "Connection: Upgrade\r\n"
                + "Sec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n"
            Self.writeAll(fd: fd, data: Data(switching.utf8))
            while true {
                let r = Darwin.read(fd, &buf, buf.count)
                if r <= 0 { break }
                Self.writeAll(fd: fd, data: Data(buf[0..<r]))
            }
            return
        }

        let body = "BACKEND-OK|\(requestLine)|\(hostLine)"
        let resp =
            "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: \(body.utf8.count)\r\nConnection: close\r\n\r\n\(body)"
        Self.writeAll(fd: fd, data: Data(resp.utf8))
    }

    private static func writeAll(fd: Int32, data: Data) {
        data.withUnsafeBytes { raw in
            guard let base = raw.baseAddress else { return }
            var offset = 0
            while offset < raw.count {
                let w = Darwin.write(fd, base.advanced(by: offset), raw.count - offset)
                if w <= 0 { break }
                offset += w
            }
        }
    }
}

final class LocalDomainsAndHTTPSTests: XCTestCase {
    private var tempRoot: URL!

    override func setUpWithError() throws {
        tempRoot = URL(fileURLWithPath: "/tmp")
            .appendingPathComponent("mp-net-\(UUID().uuidString.prefix(8))", isDirectory: true)
        try FileManager.default.createDirectory(at: tempRoot, withIntermediateDirectories: true)
    }

    override func tearDownWithError() throws {
        if let tempRoot {
            try? FileManager.default.removeItem(at: tempRoot)
        }
    }

    // MARK: - #185 Local Domains, Scoped macOS Resolver & Proxy Sync

    func testLocalDomainLifecycleDNSServerAndCrashReconciliation() throws {
        // .local (mDNS collision), bare TLDs, and unbounded TTL are refused.
        XCTAssertThrowsError(try LocalDomainConfig(ownedSuffix: "micropod.local"))
        XCTAssertThrowsError(try LocalDomainConfig(ownedSuffix: "com"))
        XCTAssertThrowsError(try LocalDomainConfig(ownedSuffix: "micropod.test", ttlSeconds: 300))

        let config = try LocalDomainConfig(ownedSuffix: "micropod.test", ttlSeconds: 5)
        let stateURL = tempRoot.appendingPathComponent("registry.json")
        let registry = try LocalDomainRegistry(config: config, stateURL: stateURL)

        let dns = LocalDomainDNSServer(registry: registry)
        let port = try dns.start(host: "127.0.0.1", port: 0)
        defer { dns.stop() }

        // Register container, Compose service, Linux machine, and Kubernetes ingress.
        let apiRec = try registry.register(
            workloadID: "ctr-api", name: "api", kind: .container,
            ipv4: "10.66.0.10", ipv6: "fd00:66::10")
        let webRec = try registry.register(
            workloadID: "cmp-web", name: "web", project: "shop", kind: .composeService,
            ipv4: "10.66.0.11")
        let vmRec = try registry.register(
            workloadID: "vm-dev", name: "devbox", kind: .machine,
            ipv4: "10.66.0.20")
        let k8sRec = try registry.register(
            workloadID: "k8s-dash", name: "dash", kind: .kubernetesIngress,
            ipv4: "10.66.0.30")

        XCTAssertEqual(apiRec.fqdn, "api.micropod.test")
        XCTAssertEqual(webRec.fqdn, "web.shop.micropod.test")
        XCTAssertEqual(vmRec.fqdn, "devbox.vm.micropod.test")
        XCTAssertEqual(k8sRec.fqdn, "dash.k8s.micropod.test")
        XCTAssertFalse(apiRec.grantsHostAccess, "DNS records must stay distinct from host-access grants")
        XCTAssertFalse(LocalDomainResolutionProof.guestHostsOnly.provesMacOSWildcardResolution)
        XCTAssertTrue(LocalDomainResolutionProof.scopedMacOSResolver.provesMacOSWildcardResolution)

        // Live UDP DNS queries for A, AAAA, NODATA, and REFUSED outside owned namespace.
        let aReply = try LocalDomainDNSServer.query(name: "api.micropod.test", type: .a, port: port)
        XCTAssertEqual(aReply.rcode, .noError)
        XCTAssertEqual(aReply.answers.first?.address, "10.66.0.10")
        XCTAssertEqual(aReply.answers.first?.ttl, 5)

        let aaaaReply = try LocalDomainDNSServer.query(name: "api.micropod.test", type: .aaaa, port: port)
        XCTAssertEqual(aaaaReply.rcode, .noError)
        XCTAssertEqual(aaaaReply.answers.first?.address, "fd00:66::10")

        let noDataV6 = try LocalDomainDNSServer.query(name: "web.shop.micropod.test", type: .aaaa, port: port)
        XCTAssertEqual(noDataV6.rcode, .noError)
        XCTAssertTrue(noDataV6.answers.isEmpty)

        let refusedExternal = try LocalDomainDNSServer.query(name: "example.com", type: .a, port: port)
        XCTAssertEqual(refusedExternal.rcode, .refused)
        XCTAssertTrue(refusedExternal.answers.isEmpty)

        // Collision refusal across distinct workloads.
        XCTAssertThrowsError(
            try registry.register(
                workloadID: "ctr-intruder", name: "api", kind: .container, ipv4: "10.66.0.99"))

        // Rename atomically withdraws old name and publishes new name.
        let renamed = try registry.rename(workloadID: "ctr-api", newName: "api-v2")
        XCTAssertEqual(renamed.fqdn, "api-v2.micropod.test")
        XCTAssertEqual(
            try LocalDomainDNSServer.query(name: "api.micropod.test", type: .a, port: port).rcode,
            .nxDomain)
        XCTAssertEqual(
            try LocalDomainDNSServer.query(name: "api-v2.micropod.test", type: .a, port: port).answers.first?.address,
            "10.66.0.10")

        // Stop -> NXDOMAIN; Start -> resolves again.
        try registry.setRunning(workloadID: "ctr-api", running: false)
        XCTAssertEqual(
            try LocalDomainDNSServer.query(name: "api-v2.micropod.test", type: .a, port: port).rcode,
            .nxDomain)
        try registry.setRunning(workloadID: "ctr-api", running: true)
        XCTAssertEqual(
            try LocalDomainDNSServer.query(name: "api-v2.micropod.test", type: .a, port: port).rcode,
            .noError)

        // Delete removes record cleanly.
        try registry.remove(workloadID: "vm-dev")
        XCTAssertEqual(
            try LocalDomainDNSServer.query(name: "devbox.vm.micropod.test", type: .a, port: port).rcode,
            .nxDomain)

        // Crash / restart reconciliation from persisted state removes orphaned entries.
        let recovered = try LocalDomainRegistry(config: config, stateURL: stateURL)
        XCTAssertEqual(recovered.listRecords().count, 3)
        try recovered.reconcile(liveRecords: [k8sRec])
        XCTAssertEqual(recovered.listRecords().map(\.fqdn), ["dash.k8s.micropod.test"])
    }

    func testScopedMacOSResolverNetworkTransitionsAndProxySync() throws {
        let config = try LocalDomainConfig(ownedSuffix: "micropod.test", ttlSeconds: 5, listenPort: 53539)
        let resolverDir = tempRoot.appendingPathComponent("etc-resolver", isDirectory: true)
        try FileManager.default.createDirectory(at: resolverDir, withIntermediateDirectories: true)

        // Pre-existing corporate/VPN resolver file must NEVER be touched or deleted.
        let corpFile = resolverDir.appendingPathComponent("corp.internal")
        let corpContent = "nameserver 10.0.0.53\nsearch_order 100\n"
        try corpContent.write(to: corpFile, atomically: true, encoding: .utf8)

        let manager = ScopedMacOSResolverManager(config: config, resolverDirectory: resolverDir)
        XCTAssertFalse(manager.isInstalled())
        try manager.install()
        XCTAssertTrue(manager.isInstalled())
        XCTAssertEqual(try String(contentsOf: corpFile, encoding: .utf8), corpContent)

        let installedText = try String(contentsOf: manager.resolverFileURL, encoding: .utf8)
        XCTAssertTrue(installedText.contains("nameserver 127.0.0.1"))
        XCTAssertTrue(installedText.contains("port 53539"))

        try manager.uninstall()
        XCTAssertFalse(manager.isInstalled())
        XCTAssertEqual(try String(contentsOf: corpFile, encoding: .utf8), corpContent)

        // Refuses to overwrite or delete a non-Micropod file at the same suffix.
        try "nameserver 8.8.8.8\n".write(to: manager.resolverFileURL, atomically: true, encoding: .utf8)
        XCTAssertThrowsError(try manager.install())
        XCTAssertThrowsError(try manager.uninstall())

        // Network transitions (VPN, search domains, sleep/wake, offline) advance epoch with bounded TTL.
        let registry = try LocalDomainRegistry(config: config, stateURL: tempRoot.appendingPathComponent("r2.json"))
        let initialEpoch = registry.currentEpoch()
        for transition: LocalDomainNetworkTransition in [
            .vpnConnect, .searchDomainChange, .sleepWake, .offline, .vpnDisconnect,
        ] {
            _ = try registry.recordNetworkTransition(transition)
        }
        XCTAssertEqual(registry.currentEpoch(), initialEpoch + 5)

        // Proxy sync: bypasses loopback + owned suffix + host gateway, redacts credentials, warns on PAC/SOCKS.
        let hostProxy = ProxyHostConfig(
            httpProxy: "http://alice:super-secret@proxy.corp:8080",
            httpsProxy: "http://alice:super-secret@proxy.corp:8443",
            socksProxy: "socks5://bob:socks-secret@proxy.corp:1080",
            pacURL: "https://user:pac-secret@wpad.corp/proxy.pac",
            noProxy: ["internal.corp"])
        let synced = try ProxyEnvironmentSync.compute(hostConfig: hostProxy)
        XCTAssertEqual(synced.environment["HTTP_PROXY"], "http://alice:super-secret@proxy.corp:8080")
        XCTAssertEqual(synced.redactedEnvironment["HTTP_PROXY"], "http://[REDACTED]@proxy.corp:8080")
        XCTAssertFalse(synced.redactedEnvironment.values.joined().contains("super-secret"))
        XCTAssertTrue(synced.bypassPatterns.contains(".micropod.test"))
        XCTAssertTrue(synced.bypassPatterns.contains("host.micropod.internal"))
        XCTAssertTrue(synced.bypassPatterns.contains("127.0.0.1"))
        XCTAssertTrue(synced.bypassPatterns.contains("internal.corp"))
        XCTAssertEqual(synced.warnings.count, 2, "PAC and SOCKS limitations must be explicitly reported")
        XCTAssertFalse(synced.warnings.joined().contains("pac-secret"))
        XCTAssertFalse(synced.warnings.joined().contains("socks-secret"))

        // Proxy loop pointing into Micropod's owned domain is rejected.
        let loopingProxy = ProxyHostConfig(httpProxy: "http://gateway.micropod.test:8080")
        XCTAssertThrowsError(try ProxyEnvironmentSync.compute(hostConfig: loopingProxy))

        // Per-workload override: disabled clears proxy env; custom replaces host proxy.
        let disabled = try ProxyEnvironmentSync.compute(hostConfig: hostProxy, override: .disabled)
        XCTAssertTrue(disabled.environment.isEmpty)
        let custom = try ProxyEnvironmentSync.compute(
            hostConfig: hostProxy,
            override: .custom(ProxyHostConfig(httpProxy: "http://10.1.2.3:3128")))
        XCTAssertEqual(custom.environment["HTTP_PROXY"], "http://10.1.2.3:3128")
        XCTAssertNil(custom.environment["HTTPS_PROXY"])
    }

    // MARK: - #186 Opt-In Local Development HTTPS CA & Reverse Proxy

    func testLocalDevelopmentCAGatesSeparationSecTrustAndUninstall() throws {
        let config = try LocalDomainConfig(ownedSuffix: "micropod.test")

        // Strictly barred from sharing SandboxCA directory.
        XCTAssertThrowsError(try LocalDevelopmentCA(config: config, directory: SandboxCA.directory))

        let caDir = tempRoot.appendingPathComponent("local-https-ca", isDirectory: true)
        let ca = try LocalDevelopmentCA(config: config, directory: caDir)
        let router = try LocalHTTPSRouter(config: config)
        let server = LocalHTTPSServer(ca: ca, router: router)

        // Disabled by default: both uninitialized and untrusted initialized states refuse issuance & TLS start.
        XCTAssertFalse(ca.isEnabled)
        XCTAssertThrowsError(try ca.issueLeafCertificate(for: "app.micropod.test"))
        XCTAssertThrowsError(try server.startHTTPS(port: 0))

        let initStatus = try ca.initialize(markTrusted: false)
        XCTAssertEqual(initStatus.trustState, .initializedUntrusted)
        XCTAssertTrue(initStatus.isSeparateFromSandboxCA)
        XCTAssertFalse(ca.isEnabled)
        XCTAssertThrowsError(try ca.issueLeafCertificate(for: "app.micropod.test"))
        XCTAssertThrowsError(try server.startHTTPS(port: 0))

        // Private key is 0600 inside 0700 dir and never appears in public state/PEM.
        var keyStat = Darwin.stat()
        XCTAssertEqual(stat(ca.caKeyURL.path, &keyStat), 0)
        XCTAssertEqual(keyStat.st_mode & 0o777, 0o600)
        var dirStat = Darwin.stat()
        XCTAssertEqual(stat(caDir.path, &dirStat), 0)
        XCTAssertEqual(dirStat.st_mode & 0o777, 0o700)

        let stateJSON = try String(contentsOf: ca.stateURL, encoding: .utf8)
        XCTAssertFalse(stateJSON.contains("PRIVATE KEY"))
        XCTAssertFalse(try ca.caCertificatePEM().contains("PRIVATE KEY"))

        // Explicit trust opt-in enables issuance strictly within owned suffix.
        _ = try ca.markTrustEstablished()
        XCTAssertTrue(ca.isEnabled)
        XCTAssertThrowsError(try ca.issueLeafCertificate(for: "example.com"))
        XCTAssertThrowsError(try ca.issueLeafCertificate(for: "evilmicropod.test"))

        let leaf = try ca.issueLeafCertificate(for: "app.micropod.test")
        // Verify with Apple's native macOS Security.framework SecTrust engine!
        XCTAssertNoThrow(
            try LocalDevelopmentCA.verifyLeafTrustWithMacOSSecTrust(
                leafDER: leaf.leafDER, caDER: leaf.caDER, hostname: "app.micropod.test"))
        XCTAssertThrowsError(
            try LocalDevelopmentCA.verifyLeafTrustWithMacOSSecTrust(
                leafDER: leaf.leafDER, caDER: leaf.caDER, hostname: "wrong.micropod.test"))

        // Actionable Keychain and helper error diagnostics.
        XCTAssertTrue(
            LocalCAKeychainError.classify(status: errSecInteractionNotAllowed, operation: "trust")
                .localizedDescription.contains("unlock-keychain"))
        XCTAssertTrue(
            LocalCAKeychainError.classify(status: errSecAuthFailed, operation: "trust")
                .localizedDescription.contains("permissionDenied"))
        XCTAssertTrue(
            LocalCAKeychainError.helperIdentityFailure(reason: "signature mismatch")
                .localizedDescription.contains("re-sign"))

        // Clean uninstall removes ONLY Micropod CA files, leaving unrelated files intact.
        let unrelated = caDir.appendingPathComponent("user-note.txt")
        try "keep-me".write(to: unrelated, atomically: true, encoding: .utf8)
        try ca.uninstall()
        XCTAssertFalse(ca.isEnabled)
        XCTAssertFalse(FileManager.default.fileExists(atPath: ca.caKeyURL.path))
        XCTAssertFalse(FileManager.default.fileExists(atPath: ca.caCertificateURL.path))
        XCTAssertTrue(FileManager.default.fileExists(atPath: unrelated.path))
    }

    func testLocalHTTPSRouterAndEndToEndHTTPHTTPSWebSocketK8sAndRotation() throws {
        let backend = try MockHTTPAndWSBackend()
        defer { backend.stop() }

        let config = try LocalDomainConfig(ownedSuffix: "micropod.test")
        let caDir = tempRoot.appendingPathComponent("ca-e2e", isDirectory: true)
        let routesFile = tempRoot.appendingPathComponent("routes.json")
        let ca = try LocalDevelopmentCA(config: config, directory: caDir)
        _ = try ca.initialize(markTrusted: true)

        let router = try LocalHTTPSRouter(config: config, stateURL: routesFile)

        // Deterministic errors: outside owned namespace, ambiguous multi-port, route collision.
        XCTAssertThrowsError(
            try router.register(
                hostname: "api.example.com", serviceID: "s0", kind: .container, selectedPort: backend.port))
        do {
            _ = try router.register(
                hostname: "multi.micropod.test", serviceID: "s-multi", kind: .container,
                declaredPorts: [8080, 9090])
            XCTFail("expected ambiguous ports error")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("ambiguous backend ports"))
        }

        _ = try router.register(
            hostname: "app.micropod.test", serviceID: "svc-app", kind: .container,
            selectedPort: backend.port, declaredPorts: [backend.port])
        _ = try router.register(
            hostname: "ws.micropod.test", serviceID: "svc-ws", kind: .composeService,
            selectedPort: backend.port)
        _ = try router.register(
            hostname: "dashboard.k8s.micropod.test", serviceID: "svc-k8s", kind: .kubernetesIngress,
            selectedPort: backend.port)

        // Route collision across distinct services is deterministically rejected.
        do {
            _ = try router.register(
                hostname: "app.micropod.test", serviceID: "svc-other", kind: .container,
                selectedPort: backend.port)
            XCTFail("expected route collision error")
        } catch {
            XCTAssertTrue(error.localizedDescription.contains("alreadyExists"))
        }

        let server = LocalHTTPSServer(ca: ca, router: router)
        let httpPort = try server.startHTTP(port: 0)
        let httpsPort = try server.startHTTPS(port: 0)
        defer { server.stop() }

        // 1. Plain HTTP routing + namespace boundary + 404 for unknown route.
        let plainOK = try LocalHTTPSProbeClient.httpGet(port: httpPort, hostHeader: "app.micropod.test", path: "/hello")
        XCTAssertTrue(plainOK.statusLine.contains("200 OK"))
        XCTAssertTrue(plainOK.body.contains("BACKEND-OK|GET /hello HTTP/1.1"))

        let plainForbidden = try LocalHTTPSProbeClient.httpGet(port: httpPort, hostHeader: "example.com", path: "/")
        XCTAssertTrue(plainForbidden.statusLine.contains("403 Forbidden"))

        let plainMissing = try LocalHTTPSProbeClient.httpGet(port: httpPort, hostHeader: "missing.micropod.test")
        XCTAssertTrue(plainMissing.statusLine.contains("404 Not Found"))

        // 2. End-to-end strict TLS HTTPS for container and Kubernetes ingress routes.
        let gen1CAPEM = try ca.caCertificatePEM()
        let httpsApp = try LocalHTTPSProbeClient.httpsGet(
            port: httpsPort, sniHostname: "app.micropod.test", path: "/secure", caPEM: gen1CAPEM)
        XCTAssertTrue(httpsApp.statusLine.contains("200 OK"))
        XCTAssertTrue(httpsApp.body.contains("BACKEND-OK|GET /secure HTTP/1.1"))

        let httpsK8s = try LocalHTTPSProbeClient.httpsGet(
            port: httpsPort, sniHostname: "dashboard.k8s.micropod.test", path: "/k8s", caPEM: gen1CAPEM)
        XCTAssertTrue(httpsK8s.statusLine.contains("200 OK"))
        XCTAssertTrue(httpsK8s.body.contains("GET /k8s HTTP/1.1"))

        // Domain fronting (SNI != Host) is rejected with 421 Misdirected Request.
        let misdirected = try LocalHTTPSProbeClient.httpsGet(
            port: httpsPort,
            sniHostname: "app.micropod.test",
            hostHeader: "dashboard.k8s.micropod.test",
            path: "/",
            caPEM: gen1CAPEM)
        XCTAssertTrue(misdirected.statusLine.contains("421 Misdirected Request"))

        // 3. Live TLS WebSocket streaming round-trip (101 Switching Protocols + echo).
        let wsResult = try LocalHTTPSProbeClient.httpsWebSocketRoundTrip(
            port: httpsPort,
            sniHostname: "ws.micropod.test",
            path: "/stream",
            caPEM: gen1CAPEM,
            message: "micropod-wss-stream-payload")
        XCTAssertTrue(wsResult.handshake.contains("101 Switching Protocols"))
        XCTAssertEqual(wsResult.echoed, "micropod-wss-stream-payload")

        // 4. CA rotation + server restart preserves all service ownership and invalidates old CA trust.
        _ = try ca.rotateCA(preserveTrustState: true)
        let gen2CAPEM = try ca.caCertificatePEM()
        XCTAssertNotEqual(gen1CAPEM, gen2CAPEM)

        server.stop()
        let restartedRouter = try LocalHTTPSRouter(config: config, stateURL: routesFile)
        XCTAssertEqual(restartedRouter.listRoutes().map(\.serviceID).sorted(), ["svc-app", "svc-k8s", "svc-ws"])

        let restartedServer = LocalHTTPSServer(ca: ca, router: restartedRouter)
        let restartedHTTPPort = try restartedServer.startHTTP(port: 0)
        let restartedHTTPSPort = try restartedServer.startHTTPS(port: 0)
        defer { restartedServer.stop() }

        // Old CA no longer verifies after rotation; new CA verifies cleanly!
        XCTAssertThrowsError(
            try LocalHTTPSProbeClient.httpsGet(
                port: restartedHTTPSPort, sniHostname: "app.micropod.test", caPEM: gen1CAPEM))
        let afterRotate = try LocalHTTPSProbeClient.httpsGet(
            port: restartedHTTPSPort, sniHostname: "app.micropod.test", path: "/rotated", caPEM: gen2CAPEM)
        XCTAssertTrue(afterRotate.statusLine.contains("200 OK"))

        // 5. Deleting a service removes its route immediately.
        try restartedRouter.removeService(serviceID: "svc-app")
        let deletedHTTP = try LocalHTTPSProbeClient.httpGet(
            port: restartedHTTPPort, hostHeader: "app.micropod.test")
        XCTAssertTrue(deletedHTTP.statusLine.contains("404 Not Found"))
        XCTAssertThrowsError(
            try LocalHTTPSProbeClient.httpsGet(
                port: restartedHTTPSPort, sniHostname: "app.micropod.test", caPEM: gen2CAPEM))
    }
}
