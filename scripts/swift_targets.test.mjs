// Tests for scripts/swift_targets.mjs: Package.swift dependency graph parsing
// and conservative test-target selection for hooks and CI.
//
//   node --test scripts/swift_targets.test.mjs
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import { parsePackageTargets, selectSwiftTests } from "./swift_targets.mjs";

const ROOT = fileURLToPath(new URL("..", import.meta.url));
const PACKAGE_SWIFT = readFileSync(join(ROOT, "Package.swift"), "utf8");

test("parses all Package.swift targets, custom paths, dependencies, and excludes", () => {
    const targets = parsePackageTargets(PACKAGE_SWIFT);
    const byName = new Map(targets.map((t) => [t.name, t]));
    assert.equal(byName.get("MicropodCore")?.kind, "target");
    assert.deepEqual(byName.get("MicropodCore")?.dependencies, ["CPtyShim"]);
    assert.equal(byName.get("MicropodSDK")?.path, "sdk/swift/Sources/MicropodSDK");
    assert.equal(byName.get("MicropodIntegrationTests")?.kind, "testTarget");
    assert.deepEqual(byName.get("MicropodIntegrationTests")?.exclude, ["Support", "Fixtures"]);
});

test("static-only and non-Swift changes skip both swift build and swift test", () => {
    for (const files of [
        ["landing/index.html", "landing/benchmarks/index.html"],
        ["blog/posts/example.mdx"],
        ["docs/performance.md", "README.md"],
        ["vmm/crates/vmm-virtio/src/lib.rs"],
        ["guest/runner/docker_http_linux.go"],
        ["dockercli/internal/cli/cli.go"],
    ]) {
        const result = selectSwiftTests(files, PACKAGE_SWIFT);
        assert.equal(result.needsBuild, false, files.join(", "));
        assert.equal(result.full, false, files.join(", "));
        assert.deepEqual(result.targets, [], files.join(", "));
    }
});

test("shared targets fan out transitively across downstream Swift test targets", () => {
    const core = selectSwiftTests(["Sources/MicropodCore/Foo.swift"], PACKAGE_SWIFT);
    assert.equal(core.needsBuild, true);
    assert.equal(core.full, false);
    for (const expected of [
        "MicropodCoreTests",
        "MicropodRuntimeTests",
        "MicropodAPITests",
        "MicropodAppTests",
        "MicropodCLITests",
        "MicropodDockerShimTests",
        "MicropodIntegrationTests",
        "MicropodMCPTests",
        "MicropodRuntimeHostKitTests",
    ]) {
        assert.ok(core.targets.includes(expected), `MicropodCore must select ${expected}`);
    }
    assert.equal(core.targets.includes("MicropodSharedFSTests"), false, "MicropodSharedFS does not depend on MicropodCore");

    const pty = selectSwiftTests(["Sources/CPtyShim/pty.c"], PACKAGE_SWIFT);
    assert.ok(pty.targets.includes("MicropodCoreTests"));
    assert.ok(pty.targets.includes("MicropodRuntimeTests"));
    assert.ok(pty.targets.includes("MicropodDockerShimTests"));

    const tcp = selectSwiftTests(["Sources/CPublishedTCP/tcp.c"], PACKAGE_SWIFT);
    assert.ok(tcp.targets.includes("MicropodRuntimeTests"));
    assert.ok(tcp.targets.includes("MicropodAppTests"));
    assert.equal(tcp.targets.includes("MicropodCoreTests"), false);

    const buildInfo = selectSwiftTests(["Sources/MicropodBuildInfo/BuildInfo.swift"], PACKAGE_SWIFT);
    assert.ok(buildInfo.targets.includes("MicropodAPITests"));
    assert.ok(buildInfo.targets.includes("MicropodCLITests"));
    assert.ok(buildInfo.targets.includes("MicropodMCPTests"));
    assert.ok(buildInfo.targets.includes("MicropodIntegrationTests"));
    assert.equal(buildInfo.targets.includes("MicropodCoreTests"), false);

    const sharedFS = selectSwiftTests(["Sources/MicropodSharedFS/Share.swift"], PACKAGE_SWIFT);
    assert.ok(sharedFS.targets.includes("MicropodSharedFSTests"));
    assert.ok(sharedFS.targets.includes("MicropodAppTests"));
    assert.ok(sharedFS.targets.includes("MicropodDockerShimTests"));
    assert.ok(sharedFS.targets.includes("MicropodIntegrationTests"));
    assert.ok(sharedFS.targets.includes("MicropodMCPTests"));
    assert.equal(sharedFS.targets.includes("MicropodCoreTests"), false);
});

test("narrow leaf targets select only their own tests and runtime fixture consumers", () => {
    const shim = selectSwiftTests(["Sources/MicropodDockerShim/Handlers.swift"], PACKAGE_SWIFT);
    assert.deepEqual(shim.targets, ["MicropodDockerShimTests", "MicropodIntegrationTests"]);

    const testOnly = selectSwiftTests(["Tests/MicropodDockerShimTests/ShimWaitTests.swift"], PACKAGE_SWIFT);
    assert.deepEqual(testOnly.targets, ["MicropodDockerShimTests"]);

    const sdk = selectSwiftTests(["sdk/swift/Sources/MicropodSDK/Client.swift"], PACKAGE_SWIFT);
    assert.equal(sdk.needsBuild, true);
    assert.equal(sdk.full, false);
    assert.deepEqual(sdk.targets, []);
});

test("manifests, shared fixtures, SWIFT_READS contracts, and unmapped Swift paths fail closed to full suite", () => {
    for (const file of [
        "Package.swift",
        "Package.resolved",
        "signing/micropod-cli.entitlements",
        "docs/contracts/rig-upgrade-drain.json",
        "guest/runner/testdata/sealed_toolchain_refs.json",
        "Tests/MicropodIntegrationTests/Support/mock-container",
        "scripts/swift_targets.mjs",
        "scripts/ci_changes.mjs",
        ".githooks/pre-push",
        "proto/micropod/v1/container.proto",
    ]) {
        const result = selectSwiftTests([file], PACKAGE_SWIFT);
        assert.equal(result.needsBuild, true, file);
        assert.equal(result.full, true, file);
        assert.ok(result.targets.includes("MicropodCoreTests"), file);
        assert.ok(result.targets.includes("MicropodDockerShimTests"), file);
    }
});
