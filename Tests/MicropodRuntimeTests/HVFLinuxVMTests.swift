import Foundation
import MicropodCore
import MicropodRuntime
import Testing

@Suite("HVF Linux VM & Fast Sandbox")
struct HVFLinuxVMTests {
    @Test("HVFVsockExecClient encodes binary frames, resize, and signals in network byte order")
    func execFrameEncoding() throws {
        let payload = Data("hello".utf8)
        let frame = HVFVsockExecClient.encodeFrame(type: 0x02, payload: payload)
        #expect(frame.count == 10)
        #expect(frame[0] == 0x02)
        #expect(Array(frame[1..<5]) == [0, 0, 0, 5])
        #expect(Data(frame[5..<10]) == payload)

        let resize = HVFVsockExecClient.encodeResize(cols: 120, rows: 40)
        #expect(resize.count == 9)
        #expect(resize[0] == 0x04)
        #expect(Array(resize[5..<9]) == [0, 120, 0, 40])

        let sig = HVFVsockExecClient.encodeSignal(9)
        #expect(sig.count == 9)
        #expect(sig[0] == 0x05)
        #expect(Array(sig[5..<9]) == [0, 0, 0, 9])

        let ping = HVFVsockExecClient.encodeFrame(type: HVFVsockExecClient.framePing)
        #expect(ping.count == 5)
        #expect(ping[0] == 0x06)
        #expect(Array(ping[1..<5]) == [0, 0, 0, 0])
    }

    @Test("HVFSandboxVM encodes inline spec as base64url and parses numeric OCI users")
    func inlineSpecAndUserParsing() throws {
        let spec = HVFSandboxVM.SpecPayload(
            hostname: "sbx",
            network: false,
            dns: [],
            tmpfsTmp: true,
            tmpSizeMiB: 0,
            fastPoweroff: true,
            shares: [.init(tag: "sbx-0", target: "/work", readOnly: true)]
        )
        let encoded = try #require(try HVFSandboxVM.encodeInlineSpec(spec))
        #expect(!encoded.contains("+"))
        #expect(!encoded.contains("/"))
        #expect(!encoded.contains("="))
        #expect(try HVFSandboxVM.encodeInlineSpec(spec, maxEncodedBytes: 10) == nil)

        #expect(HVFSandboxVM.parseNumericUser(nil) == (0, 0))
        #expect(HVFSandboxVM.parseNumericUser("1000") == (1000, 1000))
        #expect(HVFSandboxVM.parseNumericUser("1000:2000") == (1000, 2000))
        #expect(HVFSandboxVM.parseNumericUser("nobody") == (0, 0))
    }

    @Test("HVFSandboxVM routes compatible runs to HVF and falls back to VZ for VZ-only options")
    func sandboxRouting() throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("mp-hvf-sbx-test-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: dir) }

        let vmm = dir.appendingPathComponent("micropod-vmm")
        let kernel = dir.appendingPathComponent("Image")
        let initrd = dir.appendingPathComponent("mp-hvf-init.cpio")
        try Data("#!/bin/sh\n".utf8).write(to: vmm)
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: vmm.path)
        try Data("k".utf8).write(to: kernel)
        try Data("i".utf8).write(to: initrd)

        let env = [
            "MICROPOD_HVF_SANDBOX_VMM": vmm.path,
            "MICROPOD_HVF_SANDBOX_KERNEL": kernel.path,
            "MICROPOD_HVF_SANDBOX_INITRD": initrd.path,
        ]
        var opts = SandboxVM.Options(base: .image("alpine:latest"))
        #expect(HVFSandboxVM.canRun(opts, environment: env))

        var vzEnv = env
        vzEnv["MICROPOD_SANDBOX_BACKEND"] = "vz"
        #expect(!HVFSandboxVM.canRun(opts, environment: vzEnv))

        opts.rootlessDocker = true
        #expect(!HVFSandboxVM.canRun(opts, environment: env))
        opts.rootlessDocker = false

        // `--expose-host` without `--allow-net` must stay air-gapped (host-only VZ),
        // never silently promoted to HVF's full NAT egress.
        opts.network = false
        opts.exposeHost = [8080]
        #expect(!HVFSandboxVM.canRun(opts, environment: env))

        opts.network = true
        opts.exposeHost = [8080]
        #expect(HVFSandboxVM.canRun(opts, environment: env))

        opts.egress = EgressPolicy(allowHosts: ["example.com"], secrets: [])
        #expect(!HVFSandboxVM.canRun(opts, environment: env))

        // ExecRequest preserves optional OCI `user` string for guest-side passwd resolution.
        let withUser = HVFVsockExecClient.ExecRequest(argv: ["/bin/id"], user: "runner:staff")
        let decoded = try JSONDecoder().decode(
            HVFVsockExecClient.ExecRequest.self, from: try JSONEncoder().encode(withUser))
        #expect(decoded.user == "runner:staff")
    }

    @Test("HVFLinuxVMManager resolves distro aliases, validates names, and persists configs")
    func linuxVMConfigLifecycle() throws {
        #expect(HVFLinuxVMManager.resolveDistroImage("ubuntu") == "ubuntu:24.04")
        #expect(HVFLinuxVMManager.resolveDistroImage("debian") == "debian:bookworm")
        #expect(HVFLinuxVMManager.resolveDistroImage("alpine") == "alpine:latest")
        #expect(HVFLinuxVMManager.resolveDistroImage("fedora") == "fedora:41")
        #expect(HVFLinuxVMManager.resolveDistroImage("arch") == "archlinux:latest")
        #expect(HVFLinuxVMManager.resolveDistroImage("ghcr.io/foo/bar:1") == "ghcr.io/foo/bar:1")

        try HVFLinuxVMManager.validateName("dev-box.1")
        #expect(throws: Error.self) { try HVFLinuxVMManager.validateName("../escape") }
        #expect(throws: Error.self) { try HVFLinuxVMManager.validateName("") }

        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("mp-vms-test-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: dir) }
        let mgr = HVFLinuxVMManager(root: dir)
        let cfg = HVFLinuxVMManager.Config(name: "ubuntu-dev", image: "ubuntu:24.04", cpus: 4, memoryMiB: 4096)
        try mgr.saveConfig(cfg)
        let loaded = try mgr.loadConfig("ubuntu-dev")
        #expect(loaded.name == "ubuntu-dev")
        #expect(loaded.cpus == 4)
        #expect(loaded.memoryMiB == 4096)
        let listed = mgr.list()
        #expect(listed.count == 1)
        #expect(listed[0].state == "stopped")

        let st = try mgr.status("ubuntu-dev")
        #expect(st.name == "ubuntu-dev")
        #expect(st.state == "stopped")
        #expect(st.pid == nil)
        #expect(st.cpus == 4)
        #expect(st.memoryMiB == 4096)

        // Create two mock snapshot directories and inspect full metadata.
        try FileManager.default.createDirectory(
            at: mgr.snapshotsDir("ubuntu-dev").appendingPathComponent("snap-b"), withIntermediateDirectories: true)
        try FileManager.default.createDirectory(
            at: mgr.snapshotsDir("ubuntu-dev").appendingPathComponent("snap-a"), withIntermediateDirectories: true)
        let inspected = try mgr.inspect("ubuntu-dev")
        #expect(inspected.name == "ubuntu-dev")
        #expect(inspected.state == "stopped")
        #expect(inspected.snapshots == ["snap-a", "snap-b"])
        #expect(inspected.diskPath == mgr.diskPath("ubuntu-dev").path)
        #expect(inspected.execSocket == mgr.execSocket("ubuntu-dev").path)

        // Missing or deleted VM IDs fail with structured notFound errors.
        #expect(throws: Error.self) { _ = try mgr.status("missing-vm") }
        #expect(throws: Error.self) { _ = try mgr.inspect("missing-vm") }
    }

    @Test("HVFLinuxVMManager restart rejects missing VMs and cleans stale PID files")
    func linuxVMRestartMissingAndStalePID() async throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent("mp-vms-restart-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: dir) }
        let mgr = HVFLinuxVMManager(root: dir)

        do {
            try await mgr.restart("ghost-vm")
            Issue.record("expected restart of missing VM to throw")
        } catch {
            #expect(error.localizedDescription.contains("notFound"))
        }

        // Persist a VM with a stale (non-existent) PID file; stop cleans it up cleanly.
        let cfg = HVFLinuxVMManager.Config(name: "stale-vm", image: "alpine:latest")
        try mgr.saveConfig(cfg)
        try FileManager.default.createDirectory(at: mgr.runDir("stale-vm"), withIntermediateDirectories: true)
        try "999999\n".write(to: mgr.pidFile("stale-vm"), atomically: true, encoding: .utf8)
        #expect(try mgr.status("stale-vm").state == "stopped")
        try await mgr.stop("stale-vm")
        #expect(!FileManager.default.fileExists(atPath: mgr.pidFile("stale-vm").path))
    }
}
