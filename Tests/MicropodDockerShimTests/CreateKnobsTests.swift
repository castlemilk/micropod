import MicropodCore
import XCTest

@testable import MicropodDockerShim

/// Docker create-knob passthrough: resources Docker clients set in
/// HostConfig must reach `container run` instead of being silently dropped
/// (every container got the 4-CPU/1G/64M-shm defaults regardless).
final class CreateKnobsTests: XCTestCase {
    private static func request(
        nanoCpus: Int64? = nil,
        memory: Int64? = nil,
        shmSize: Int64? = nil,
        tmpfs: [String: String]? = nil,
        dns: [String]? = nil,
        dnsSearch: [String]? = nil,
        ulimits: [DockerUlimit]? = nil,
        entrypoint: [String]? = nil,
        cmd: [String]? = nil
    ) throws -> ContainerRunRequest {
        var body = DockerCreateRequest(Image: "alpine:3.22")
        var hostConfig = DockerHostConfig()
        hostConfig.NanoCpus = nanoCpus
        hostConfig.Memory = memory
        hostConfig.ShmSize = shmSize
        hostConfig.Tmpfs = tmpfs
        hostConfig.Dns = dns
        hostConfig.DnsSearch = dnsSearch
        hostConfig.Ulimits = ulimits
        body.HostConfig = hostConfig
        body.Entrypoint = entrypoint
        body.Cmd = cmd
        return try Router.buildRunRequest(from: body, name: nil)
    }

    func testNanoCpusMapsToWholeAndFractionalCPUs() throws {
        XCTAssertEqual(try Self.request(nanoCpus: 2_000_000_000).cpus, 2.0)
        XCTAssertEqual(try Self.request(nanoCpus: 250_000_000).cpus, 0.25)
        XCTAssertEqual(try Self.request(nanoCpus: 500_000_000).cpus, 0.5)
        XCTAssertEqual(try Self.request(nanoCpus: 1_500_000_000).cpus, 1.5)
        XCTAssertThrowsError(try Self.request(nanoCpus: -500_000_000))
    }

    func testNanoCpusAbsentMeansDefault() throws {
        XCTAssertNil(try Self.request().cpus)
        XCTAssertNil(try Self.request(nanoCpus: 0).cpus)
    }

    func testMemoryAndShmBytesToMiB() throws {
        let request = try Self.request(memory: 512 * 1024 * 1024, shmSize: 256 * 1024 * 1024)
        XCTAssertEqual(request.memory, "512MiB")
        XCTAssertEqual(request.shmSize, "256MiB")
    }

    func testTmpfsKeysSortedAndOptionsPreserved() throws {
        let request = try Self.request(tmpfs: ["/b": "size=10m,noexec", "/a": ""])
        XCTAssertEqual(request.tmpfs, ["/a", "/b:size=10m,noexec"])
    }

    func testDnsPassthroughFiltersEmpties() throws {
        let request = try Self.request(dns: ["8.8.8.8", ""], dnsSearch: ["example.com"])
        XCTAssertEqual(request.dns, ["8.8.8.8"])
        XCTAssertEqual(request.dnsSearch, ["example.com"])
    }

    func testUlimitsMappingPreservesUnlimitedAndRejectsMalformed() throws {
        let request = try Self.request(ulimits: [
            DockerUlimit(Name: "nofile", Soft: 1024, Hard: 2048),
            DockerUlimit(Name: "nproc", Soft: 512, Hard: 512),
            DockerUlimit(Name: "memlock", Soft: -1, Hard: -1),
            DockerUlimit(Name: "core", Soft: 0, Hard: -1),
            DockerUlimit(Name: "", Soft: 1, Hard: 1),
        ])
        XCTAssertEqual(
            request.ulimits,
            ["nofile=1024:2048", "nproc=512", "memlock=unlimited", "core=0:unlimited"])
        XCTAssertThrowsError(
            try Self.request(ulimits: [DockerUlimit(Name: "nofile", Soft: -2, Hard: 10)]))
        XCTAssertThrowsError(
            try Self.request(ulimits: [DockerUlimit(Name: "nofile", Soft: 2048, Hard: 1024)]))
    }

    func testEntrypointSplitsHeadFromTail() throws {
        // Single-element entrypoints behave exactly as before.
        var request = try Self.request(entrypoint: ["echo"], cmd: ["hi"])
        XCTAssertEqual(request.entrypoint, "echo")
        XCTAssertEqual(request.arguments, ["hi"])
        // Multi-element entrypoints split head/tail instead of space-joining
        // (the join produced "failed to find target executable 'sh -c ...'").
        request = try Self.request(entrypoint: ["sh", "-c", "echo ep-works"], cmd: ["ignored"])
        XCTAssertEqual(request.entrypoint, "sh")
        XCTAssertEqual(request.arguments, ["-c", "echo ep-works", "ignored"])
        // Absent/empty entrypoints omit the flag and pass Cmd through.
        request = try Self.request(cmd: ["echo", "hi"])
        XCTAssertNil(request.entrypoint)
        XCTAssertEqual(request.arguments, ["echo", "hi"])
        request = try Self.request(entrypoint: [""], cmd: ["echo"])
        XCTAssertNil(request.entrypoint)
        XCTAssertEqual(request.arguments, ["echo"])
    }

    func testCpuCountStringRejectsFloatSpelling() throws {
        // Apple rejects "2.0" outright (verified live): whole Doubles must
        // render as integers, in both run and build commands.
        XCTAssertEqual(ContainerCommandFactory.cpuCountString(2.0), "2")
        XCTAssertEqual(ContainerCommandFactory.cpuCountString(0.0), "0")
        let runArgs = ContainerCommandFactory.run(
            ContainerRunRequest(
                image: "alpine:3.22", name: nil, detach: true, cpus: 2.0,
                memory: nil, env: [], envFiles: [], publishedPorts: [],
                volumes: [], tmpfs: [], labels: [], interactive: false,
                tty: false, useInit: false, readOnly: false, rosetta: false,
                user: nil, shmSize: nil, dns: [], dnsSearch: [], capAdd: [],
                capDrop: [], ulimits: [], networks: [], platform: nil,
                workdir: nil, entrypoint: nil, arguments: [])
        ).arguments
        XCTAssertTrue(
            runArgs.contains("--cpus") && !runArgs.contains("2.0"),
            "args were \(runArgs)")
        XCTAssertEqual(runArgs[runArgs.firstIndex(of: "--cpus")! + 1], "2")
    }

    func testHostConfigPrivilegedMapsToPrivilegedProfile() throws {
        var body = DockerCreateRequest(Image: "docker:dind")
        var hostConfig = DockerHostConfig()
        hostConfig.Privileged = true
        body.HostConfig = hostConfig
        let request = try Router.buildRunRequest(from: body, name: nil)
        XCTAssertTrue(request.privileged)
        let runArgs = ContainerCommandFactory.run(request).arguments
        XCTAssertEqual(runArgs[runArgs.firstIndex(of: "--cap-add")! + 1], "ALL")
        XCTAssertEqual(runArgs[runArgs.firstIndex(of: "--read-only-path")! + 1], "NONE")
        XCTAssertEqual(runArgs[runArgs.firstIndex(of: "--masked-path")! + 1], "NONE")
        XCTAssertFalse(try Self.request().privileged, "absent Privileged stays unprivileged")
    }

    func testEntrypointEmptyStringMarksClearEntrypointAndEmitsEmptyFlag() throws {
        let cleared = try Self.request(entrypoint: [""], cmd: ["echo", "direct"])
        XCTAssertNil(cleared.entrypoint)
        XCTAssertTrue(cleared.clearEntrypoint)
        XCTAssertEqual(cleared.arguments, ["echo", "direct"])
        let args = ContainerCommandFactory.run(cleared).arguments
        let idx = try XCTUnwrap(args.firstIndex(of: "--entrypoint"))
        XCTAssertEqual(args[idx + 1], "")

        let omitted = try Self.request(cmd: ["echo", "hi"])
        XCTAssertFalse(omitted.clearEntrypoint)
    }

    func testHostConfigUnsupportedKnobsFailClosedAndMountsCpuQuotaTranslate() throws {
        func makeReq(_ configure: (inout DockerHostConfig) -> Void) throws -> ContainerRunRequest {
            var body = DockerCreateRequest(Image: "alpine:3.22")
            var hc = DockerHostConfig()
            configure(&hc)
            body.HostConfig = hc
            return try Router.buildRunRequest(from: body, name: nil)
        }

        // Unsupported isolation/device fields fail closed instead of being dropped (#201).
        XCTAssertThrowsError(try makeReq { $0.Devices = [DockerDeviceMapping(PathOnHost: "/dev/fuse")] })
        XCTAssertThrowsError(try makeReq { $0.SecurityOpt = ["seccomp=unconfined"] })
        XCTAssertThrowsError(try makeReq { $0.Sysctls = ["net.ipv4.ip_forward": "1"] })
        XCTAssertThrowsError(try makeReq { $0.PidMode = "host" })
        XCTAssertThrowsError(try makeReq { $0.IpcMode = "host" })
        XCTAssertThrowsError(try makeReq { $0.UTSMode = "host" })
        XCTAssertThrowsError(try makeReq { $0.CgroupnsMode = "host" })
        XCTAssertThrowsError(try makeReq { $0.OomKillDisable = true })
        XCTAssertThrowsError(try makeReq { $0.PidsLimit = 128 })
        XCTAssertThrowsError(try makeReq { $0.CpusetCpus = "0-1" })
        XCTAssertThrowsError(try makeReq { $0.Mounts = [DockerHostMount(Type: "npipe", Source: "x", Target: "/x")] })

        // Benign Docker defaults pass through cleanly.
        let benign = try makeReq {
            $0.PidMode = "private"
            $0.IpcMode = "shareable"
            $0.UTSMode = "private"
            $0.CgroupnsMode = "private"
            $0.OomKillDisable = false
            $0.PidsLimit = 0
        }
        XCTAssertEqual(benign.image, "alpine:3.22")

        // Structured Mounts and legacy CpuQuota/CpuPeriod translate accurately.
        let translated = try makeReq {
            $0.CpuQuota = 150_000
            $0.CpuPeriod = 100_000
            $0.Mounts = [
                DockerHostMount(Type: "bind", Source: "/work/src", Target: "/src", ReadOnly: true),
                DockerHostMount(Type: "volume", Source: "data-vol", Target: "/data", ReadOnly: false),
                DockerHostMount(Type: "tmpfs", Target: "/run/tmp"),
            ]
        }
        XCTAssertEqual(translated.cpus, 1.5)
        XCTAssertTrue(translated.volumes.contains("/work/src:/src:ro"))
        XCTAssertTrue(translated.volumes.contains("data-vol:/data"))
        XCTAssertTrue(translated.tmpfs.contains("/run/tmp"))
    }
}
