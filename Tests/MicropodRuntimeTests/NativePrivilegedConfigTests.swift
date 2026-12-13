import ContainerizationOCI
import Foundation
import MicropodCore
import XCTest

@testable import MicropodRuntime

/// Native backend: `privileged` becomes explicit empty `readonlyPaths` /
/// `maskedPaths` (what `container run --read-only-path NONE --masked-path
/// NONE` records), and unprivileged creates keep the runtime defaults by
/// emitting neither key.
final class NativePrivilegedConfigTests: XCTestCase {
    func testPrivilegedClearsDefaultPaths() {
        let paths = NativeConfigBuilder.privilegedPaths(ContainerRunRequest(image: "docker:dind", privileged: true))
        XCTAssertEqual(paths["readonlyPaths"], .array([]))
        XCTAssertEqual(paths["maskedPaths"], .array([]))
    }

    func testUnprivilegedKeepsRuntimeDefaults() {
        XCTAssertTrue(NativeConfigBuilder.privilegedPaths(ContainerRunRequest(image: "alpine:3.20")).isEmpty)
    }

    func testPrivilegedCapAddIsAll() {
        let request = ContainerRunRequest(image: "docker:dind", capAdd: ["CAP_NET_ADMIN"], privileged: true)
        XCTAssertEqual(NativeConfigBuilder.normalizeCapabilities(request.effectiveCapAdd), [.string("ALL")])
    }

    /// With a drop, the native config never carries `ALL` (the runtime would
    /// add it after dropping and re-grant the dropped capability).
    func testPrivilegedWithDropExpandsAll() {
        let request = ContainerRunRequest(image: "docker:dind", capDrop: ["CAP_NET_RAW"], privileged: true)
        let add = NativeConfigBuilder.normalizeCapabilities(request.effectiveCapAdd)
        XCTAssertFalse(add.contains(.string("ALL")))
        XCTAssertFalse(add.contains(.string("CAP_NET_RAW")))
        XCTAssertEqual(add.count, 40)
    }

    func testEffectiveCPUsPreservesFractionalQuotasAndRejectsInvalid() throws {
        XCTAssertEqual(try NativeConfigBuilder.effectiveCPUs(requested: 0.25, defaultCPUs: 4), 0.25)
        XCTAssertEqual(try NativeConfigBuilder.effectiveCPUs(requested: 0.5, defaultCPUs: 4), 0.5)
        XCTAssertEqual(try NativeConfigBuilder.effectiveCPUs(requested: 1.5, defaultCPUs: 4), 1.5)
        XCTAssertEqual(try NativeConfigBuilder.effectiveCPUs(requested: nil, defaultCPUs: 4), 4.0)
        XCTAssertThrowsError(try NativeConfigBuilder.effectiveCPUs(requested: 0, defaultCPUs: 4))
        XCTAssertThrowsError(try NativeConfigBuilder.effectiveCPUs(requested: -0.5, defaultCPUs: 4))
        XCTAssertThrowsError(try NativeConfigBuilder.effectiveCPUs(requested: .nan, defaultCPUs: 4))
    }

    func testTmpfsOptionsAndUnlimitedUlimitsParseCleanly() throws {
        let request = ContainerRunRequest(
            image: "alpine:3.20",
            tmpfs: ["/run:rw,noexec,size=64m", "/tmp"],
            ulimits: ["memlock=unlimited", "nofile=1024:unlimited"])
        let mounts = try NativeConfigBuilder.parseMounts(request: request)
        XCTAssertEqual(mounts.count, 2)
        if case .tmpfs(let dest, let opts) = mounts[0] {
            XCTAssertEqual(dest, "/run")
            XCTAssertEqual(opts, ["rw", "noexec", "size=64m"])
        } else {
            XCTFail("expected tmpfs mount for /run")
        }
        let rlimits = try NativeConfigBuilder.parseRlimits(request.ulimits)
        XCTAssertEqual(rlimits.count, 2)
        if case .object(let memlock) = rlimits[0] {
            XCTAssertEqual(memlock["limit"], .string("RLIMIT_MEMLOCK"))
            XCTAssertEqual(memlock["soft"], .number(Double(UInt64.max)))
            XCTAssertEqual(memlock["hard"], .number(Double(UInt64.max)))
        } else {
            XCTFail("expected rlimit object for memlock")
        }
    }

    func testClearEntrypointAndBareEnvUnsetMatchDockerSemantics() throws {
        let rawConfig = """
            {
              "Env": ["KEEP=1", "DROP_ME=from-image", "OVERRIDE=old"],
              "Entrypoint": ["/bin/image-ep", "--flag"],
              "Cmd": ["default-arg"],
              "WorkingDir": "/app"
            }
            """
        let imageConfig = try JSONDecoder().decode(ImageConfig.self, from: Data(rawConfig.utf8))

        // Entrypoint: [""] clears image ENTRYPOINT and bare env name unsets inherited image key.
        let request = ContainerRunRequest(
            image: "alpine:3.20",
            env: ["DROP_ME", "OVERRIDE=new", "ADDED=yes"],
            clearEntrypoint: true,
            arguments: ["/bin/echo", "hello"])
        let process = try NativeConfigBuilder.initProcess(request: request, imageConfig: imageConfig)
        guard case .object(let fields) = process else {
            return XCTFail("expected process object")
        }
        XCTAssertEqual(fields["executable"], JSONValue.string("/bin/echo"))
        XCTAssertEqual(fields["arguments"], JSONValue.array([.string("hello")]))
        guard case .array(let envValues)? = fields["environment"] else {
            return XCTFail("expected environment array")
        }
        let envStrings = envValues.compactMap { value -> String? in
            if case .string(let s) = value { return s }
            return nil
        }
        XCTAssertTrue(envStrings.contains("KEEP=1"))
        XCTAssertTrue(envStrings.contains("OVERRIDE=new"))
        XCTAssertTrue(envStrings.contains("ADDED=yes"))
        XCTAssertFalse(envStrings.contains { $0.hasPrefix("DROP_ME=") })
    }
}
