// scripts/verify_release_payload.sh refuses a release whose HVF runtime is
// absent, incomplete or unsigned. Run: node --test scripts/verify_release_payload.test.mjs
import assert from "node:assert/strict";
import { test, before, after } from "node:test";
import { spawn, spawnSync } from "node:child_process";
import { chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { basename, dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const repo = join(dirname(fileURLToPath(import.meta.url)), "..");
const script = join(repo, "scripts/verify_release_payload.sh");
const entitlements = join(repo, "signing/micropod-vmm.entitlements");
const cliEntitlements = join(repo, "signing/micropod-cli.entitlements");
const source = "0123456789abcdef0123456789abcdef01234567";
let scratch;
let vmmTemplate;
let vmmEntitledTemplate;
let cliEntitledTemplate;
let plainSignedTemplate;

function run(command, args, options = {}) {
    const result = spawnSync(command, args, { encoding: "utf8", ...options });
    assert.equal(result.status, 0, `${command} ${args.join(" ")}: ${result.stderr}`);
    return result;
}

before(() => {
    scratch = mkdtempSync(join(tmpdir(), "verify-release-payload-test-"));
    // A real arm64 Mach-O, so codesign and lipo see what a release VMM is.
    // Pre-sign each flavor once so fixtures copy instead of running codesign hundreds of times.
    vmmTemplate = join(scratch, "vmm-template");
    run("cc", ["-arch", "arm64", "-x", "c", "-", "-o", vmmTemplate], { input: "int main(void) { return 0; }\n" });
    vmmEntitledTemplate = join(scratch, "vmm-entitled-template");
    copyFileSync(vmmTemplate, vmmEntitledTemplate);
    chmodSync(vmmEntitledTemplate, 0o755);
    signMachO(vmmEntitledTemplate, "entitled", entitlements);
    cliEntitledTemplate = join(scratch, "cli-entitled-template");
    copyFileSync(vmmTemplate, cliEntitledTemplate);
    chmodSync(cliEntitledTemplate, 0o755);
    signMachO(cliEntitledTemplate, "entitled", cliEntitlements);
    plainSignedTemplate = join(scratch, "plain-signed-template");
    copyFileSync(vmmTemplate, plainSignedTemplate);
    chmodSync(plainSignedTemplate, 0o755);
    signMachO(plainSignedTemplate, "plain", null);
});
after(() => rmSync(scratch, { recursive: true, force: true }));

let serial = 0;
function fresh(name) {
    const dir = join(scratch, `${name}-${++serial}`);
    mkdirSync(dir, { recursive: true });
    return dir;
}

// A Linux ELF64 little-endian header for `machine` (0xb7 is AArch64).
function elf(machine = 0xb7) {
    const bytes = Buffer.alloc(64);
    Buffer.from([0x7f, 0x45, 0x4c, 0x46, 2, 1, 1]).copy(bytes);
    bytes.writeUInt16LE(2, 16);
    bytes.writeUInt16LE(machine, 18);
    return bytes;
}
function kernel() {
    const bytes = Buffer.alloc(256, 0x11);
    bytes.write("ARMd", 56, "latin1");
    return bytes;
}
const initrd = () => Buffer.from("070701" + "0".repeat(104) + "TRAILER!!!\0");

function file(path, bytes, mode = 0o644) {
    mkdirSync(dirname(path), { recursive: true });
    writeFileSync(path, bytes);
    chmodSync(path, mode);
}

// signMachO(path, entitlementPath): signs with optional entitlement or removes signature.
function signMachO(path, how = "entitled", entitlementPath = entitlements) {
    if (how === "unsigned") return run("codesign", ["--remove-signature", path]);
    const extra = how === "entitled" && entitlementPath ? ["--entitlements", entitlementPath] : [];
    run("codesign", ["--force", "--sign", "-", ...extra, path]);
}

function signVMM(path, how = "entitled") {
    signMachO(path, how, entitlements);
}

// The HVF runtime in one layout: the VMM in `bin`, the rest in `resources`.
function payload(bin, resources, { engineCommit = source, engineDirty = false } = {}) {
    const vmm = join(bin, "micropod-vmm");
    mkdirSync(bin, { recursive: true });
    copyFileSync(vmmEntitledTemplate, vmm);
    chmodSync(vmm, 0o755);
    file(join(resources, "vmlinux-hvf"), kernel());
    file(join(resources, "mp-hvf-init.cpio"), initrd());
    const tools = join(resources, "micropod-oci-tools");
    for (const name of [
        "crun-1.31-arm64",
        "runner/bin/containerd",
        "runner/bin/containerd-shim-runc-v2",
        "runner/bin/job",
        "runner/bin/buildkitd",
        "runner/emulators/qemu-x86_64",
        "e2fsprogs/e2fsck",
        "e2fsprogs/resize2fs",
        "runner/cni/bridge",
        "runner/cni/macvlan",
        "runner/cni/host-local",
        "runner/cni/loopback",
    ]) {
        file(join(tools, name), elf(), 0o755);
    }
    file(join(tools, "runner/start.sh"), "#!/bin/sh\nexit 0\n", 0o755);
    file(join(tools, "runner/cni/micropod-bridge"), "#!/bin/sh\nexit 0\n", 0o755);
    file(join(tools, "runner/buildkitd.toml"), "[grpc]\n");
    file(join(tools, "runner/containerd.toml"), "version = 3\n");
    file(join(tools, "runner/emulators/qemu-x86_64.copyright"), "QEMU GPL-2.0\n");
    file(join(tools, "runner/emulators/SOURCE"), "qemu 1:10.0.13+ds-0+deb13u1\n");
    file(join(tools, "runner/manifest.json"), JSON.stringify({ engineCommit, engineDirty, cacheApi: 1, buildkit: "v0.26.2", capabilities: ["caches", "buildkit", "grpc-build", "platform-linux-amd64"] }));
}

function app(dir, options) {
    const bundle = join(dir, "Micropod.app");
    const bin = join(bundle, "Contents/MacOS");
    const res = join(bundle, "Contents/Resources");
    payload(bin, res, options);
    for (const [name, template] of [
        ["MicropodAPI", cliEntitledTemplate],
        ["micropod-cli", cliEntitledTemplate],
        ["MicropodMCP", plainSignedTemplate],
        ["micropod-docker", plainSignedTemplate],
    ]) {
        const dest = join(bin, name);
        copyFileSync(template, dest);
        chmodSync(dest, 0o755);
    }
    file(join(res, "micropod-guest"), elf(), 0o755);
    file(join(res, "micropod-docker-NOTICE.txt"), "Micropod's docker command (micropod-docker)\n");
    file(join(res, "release-manifest.json"), JSON.stringify({
        schema: 1, version: "0.14.1", sourceRevision: source, channel: "stable",
        publishedAt: "2026-12-01T00:00:00Z", protocolVersion: 1, minimumUpdateVersion: "0.13.6",
        hvfPayload: { digest: "a".repeat(64), files: {} },
    }));
    file(join(bundle, "Contents/Info.plist"), "<plist/>\n");
    return bundle;
}

function verify(...args) {
    return verifyWith({}, ...args);
}

function verifyWith(env, ...args) {
    const result = spawnSync("bash", [script, ...args], { encoding: "utf8", env: { ...process.env, GITHUB_ACTIONS: "", ...env } });
    return { status: result.status, stderr: result.stderr, stdout: result.stdout };
}

function verifyAsync(...args) {
    return new Promise((finish, fail) => {
        const child = spawn("bash", [script, ...args], { env: { ...process.env, GITHUB_ACTIONS: "" } });
        let stdout = "";
        let stderr = "";
        child.stdout.setEncoding("utf8");
        child.stderr.setEncoding("utf8");
        child.stdout.on("data", (chunk) => { stdout += chunk; });
        child.stderr.on("data", (chunk) => { stderr += chunk; });
        child.on("error", fail);
        child.on("close", (status) => finish({ status, stderr, stdout }));
    });
}

async function runPool(items, concurrency, fn) {
    let cursor = 0;
    const workers = Array.from({ length: Math.min(concurrency, items.length) }, async () => {
        while (cursor < items.length) {
            const index = cursor++;
            await fn(items[index]);
        }
    });
    await Promise.all(workers);
}

function assertRefused(result, ...fragments) {
    assert.equal(result.status, 1, `expected a refusal, got ${result.status}: ${result.stdout}${result.stderr}`);
    for (const fragment of fragments) assert.ok(result.stderr.includes(fragment), `stderr lacks "${fragment}":\n${result.stderr}`);
}

const assets = [
    ["Contents/MacOS/micropod-vmm", "HVF asset micropod-vmm is missing"],
    ["Contents/Resources/vmlinux-hvf", "HVF asset vmlinux-hvf is missing"],
    ["Contents/Resources/mp-hvf-init.cpio", "HVF asset mp-hvf-init.cpio is missing"],
    ["Contents/Resources/micropod-oci-tools", "HVF asset micropod-oci-tools/ (guest tool bundle) is missing"],
    ["Contents/Resources/micropod-oci-tools/runner/bin/job", "HVF asset micropod-oci-tools/runner/bin/job is missing"],
    ["Contents/Resources/micropod-oci-tools/runner/bin/buildkitd", "HVF asset micropod-oci-tools/runner/bin/buildkitd is missing"],
    ["Contents/Resources/micropod-oci-tools/runner/bin/containerd", "HVF asset micropod-oci-tools/runner/bin/containerd is missing"],
    ["Contents/Resources/micropod-oci-tools/runner/bin/containerd-shim-runc-v2", "micropod-oci-tools/runner/bin/containerd-shim-runc-v2 is missing"],
    ["Contents/Resources/micropod-oci-tools/crun-1.31-arm64", "HVF asset micropod-oci-tools/crun-1.31-arm64 is missing"],
    ["Contents/Resources/micropod-oci-tools/runner/start.sh", "HVF asset micropod-oci-tools/runner/start.sh is missing"],
    ["Contents/Resources/micropod-oci-tools/runner/buildkitd.toml", "HVF asset micropod-oci-tools/runner/buildkitd.toml is missing"],
    ["Contents/Resources/micropod-oci-tools/runner/containerd.toml", "HVF asset micropod-oci-tools/runner/containerd.toml is missing"],
    ["Contents/Resources/micropod-oci-tools/runner/manifest.json", "HVF asset micropod-oci-tools/runner/manifest.json is missing"],
    ["Contents/Resources/micropod-oci-tools/runner/emulators/qemu-x86_64", "HVF asset micropod-oci-tools/runner/emulators/qemu-x86_64 is missing"],
    ["Contents/Resources/micropod-oci-tools/runner/emulators/qemu-x86_64.copyright", "HVF asset micropod-oci-tools/runner/emulators/qemu-x86_64.copyright is missing"],
    ["Contents/Resources/micropod-oci-tools/runner/emulators/SOURCE", "HVF asset micropod-oci-tools/runner/emulators/SOURCE is missing"],
    ["Contents/Resources/micropod-oci-tools/e2fsprogs/e2fsck", "HVF asset micropod-oci-tools/e2fsprogs/e2fsck is missing"],
    ["Contents/Resources/micropod-oci-tools/e2fsprogs/resize2fs", "HVF asset micropod-oci-tools/e2fsprogs/resize2fs is missing"],
    ["Contents/Resources/micropod-oci-tools/runner/cni/bridge", "HVF asset micropod-oci-tools/runner/cni/bridge is missing"],
    ["Contents/Resources/micropod-oci-tools/runner/cni/micropod-bridge", "HVF asset micropod-oci-tools/runner/cni/micropod-bridge is missing"],
    ["Contents/Resources/micropod-guest", "micropod-guest is missing"],
    ["Contents/Resources/release-manifest.json", "release-manifest.json is missing"],
    ["Contents/MacOS/MicropodAPI", "MicropodAPI is missing"],
    ["Contents/MacOS/micropod-cli", "micropod-cli is missing"],
    ["Contents/MacOS/MicropodMCP", "MicropodMCP is missing"],
    ["Contents/MacOS/micropod-docker", "micropod-docker is missing"],
    ["Contents/Resources/micropod-docker-NOTICE.txt", "micropod-docker-NOTICE.txt is missing"],
];

test("a complete app bundle passes and its assets are summarised with their sizes", () => {
    const bundle = app(fresh("complete"));
    const summary = join(scratch, "summary-complete.md");
    const result = verify("--source", source, "--summary", summary, bundle);
    assert.equal(result.status, 0, result.stderr);
    const table = readFileSync(summary, "utf8");
    for (const [name, bytes] of [["micropod-vmm", null], ["vmlinux-hvf", 256], ["mp-hvf-init.cpio", initrd().length]]) {
        const row = table.split("\n").find((line) => line.startsWith(`| Micropod.app | ${name} |`));
        assert.ok(row, `no summary row for ${name}:\n${table}`);
        const size = Number(row.split("|")[3]);
        assert.ok(size > 0, row);
        if (bytes !== null) assert.equal(size, bytes, row);
    }
    assert.match(table, /\| Micropod\.app \| micropod-oci-tools\/ \| [1-9][0-9]* \| 19 files \|/);
});

test("a bundle missing any one HVF asset fails and names it", async () => {
    await runPool(assets, 6, async ([relative, message]) => {
        const bundle = app(fresh("missing"));
        rmSync(join(bundle, relative), { recursive: true, force: true });
        assertRefused(await verifyAsync(bundle), message);
    });
});

test("every missing asset is reported, not just the first", () => {
    const bundle = join(fresh("empty"), "Micropod.app");
    mkdirSync(join(bundle, "Contents/MacOS"), { recursive: true });
    const result = verify(bundle);
    assertRefused(result, "micropod-vmm is missing", "vmlinux-hvf is missing", "mp-hvf-init.cpio is missing",
        "micropod-oci-tools/ (guest tool bundle) is missing", "MicropodAPI is missing",
        "micropod-cli is missing", "MicropodMCP is missing", "micropod-docker is missing",
        "micropod-docker-NOTICE.txt is missing", "micropod-guest is missing", "release-manifest.json is missing");
    assert.match(result.stderr, /failed with 11 problem\(s\)/);
});

test("empty, symlinked, non-executable or foreign-architecture assets fail", async () => {
    const cases = [
        ["Contents/Resources/vmlinux-hvf", (path) => writeFileSync(path, ""), "vmlinux-hvf is empty"],
        ["Contents/Resources/vmlinux-hvf", (path) => writeFileSync(path, Buffer.alloc(256)), "vmlinux-hvf is not an ARM64 Linux Image"],
        ["Contents/Resources/mp-hvf-init.cpio", (path) => writeFileSync(path, "not an initramfs"), "mp-hvf-init.cpio is not a cpio initramfs"],
        ["Contents/Resources/micropod-oci-tools/runner/bin/job", (path) => writeFileSync(path, elf(0x3e)), "runner/bin/job is not a Linux arm64 executable"],
        ["Contents/Resources/micropod-oci-tools/runner/bin/buildkitd", (path) => copyFileSync(vmmTemplate, path), "runner/bin/buildkitd is not a Linux arm64 executable"],
        ["Contents/Resources/micropod-oci-tools/runner/bin/job", (path) => chmodSync(path, 0o644), "runner/bin/job is not executable"],
        ["Contents/Resources/vmlinux-hvf", (path) => { const outside = join(dirname(path), "../../../kernel-elsewhere"); writeFileSync(outside, kernel()); rmSync(path); symlinkSync(outside, path); }, "vmlinux-hvf is a symlink"],
        ["Contents/Resources/micropod-oci-tools", (path) => { const outside = join(dirname(path), "../../../tools-elsewhere"); run("mv", [path, outside]); symlinkSync(outside, path); }, "micropod-oci-tools/ (guest tool bundle) is missing"],
        ["Contents/MacOS/micropod-vmm", (path) => writeFileSync(path, "#!/bin/sh\n"), "micropod-vmm is not an arm64 Mach-O"],
    ];
    await runPool(cases, 6, async ([relative, mutate, message]) => {
        const bundle = app(fresh("malformed"));
        mutate(join(bundle, relative));
        assertRefused(await verifyAsync(bundle), message);
    });
});

test("an unsigned VMM, or one signed without the hypervisor entitlement, fails", async () => {
    const unsigned = app(fresh("unsigned"));
    signVMM(join(unsigned, "Contents/MacOS/micropod-vmm"), "unsigned");

    const plain = app(fresh("plain"));
    signVMM(join(plain, "Contents/MacOS/micropod-vmm"), "plain");

    const tampered = app(fresh("tampered"));
    const vmm = join(tampered, "Contents/MacOS/micropod-vmm");
    const bytes = readFileSync(vmm);
    bytes[0x2000] ^= 0xff; // inside __TEXT: the code no longer matches its signature
    writeFileSync(vmm, bytes);

    const [rUnsigned, rPlain, rTampered] = await Promise.all([
        verifyAsync(unsigned),
        verifyAsync(plain),
        verifyAsync(tampered),
    ]);
    assertRefused(rUnsigned, "micropod-vmm is unsigned or its signature is invalid");
    assertRefused(rPlain, "micropod-vmm is not signed with com.apple.security.hypervisor");
    assertRefused(rTampered, "micropod-vmm is unsigned or its signature is invalid");
});

test("--developer-id refuses an ad-hoc signed VMM and an unsealed app", async () => {
    const bundle = app(fresh("adhoc"));
    const [ok, dev] = await Promise.all([verifyAsync(bundle), verifyAsync("--developer-id", bundle)]);
    assert.equal(ok.status, 0);
    assertRefused(dev, "micropod-vmm is not signed with a Developer ID Application identity",
        "micropod-vmm is not signed with the hardened runtime", "the app's signature does not seal its contents");
});

test("--source pins the guest engine to the release commit, built from a clean tree", async () => {
    const other = app(fresh("other-commit"), { engineCommit: "f".repeat(40) });
    const dirty = app(fresh("dirty"), { engineDirty: true });
    const bundle = app(fresh("no-buildkit"));
    writeFileSync(join(bundle, "Contents/Resources/micropod-oci-tools/runner/manifest.json"), JSON.stringify({ engineCommit: source, capabilities: [] }));
    const noAmd64 = app(fresh("no-amd64"));
    writeFileSync(join(noAmd64, "Contents/Resources/micropod-oci-tools/runner/manifest.json"), JSON.stringify({ engineCommit: source, capabilities: ["caches", "buildkit", "grpc-build"] }));
    const [rOther, rDirty, rNoBuildkit, rNoAmd64] = await Promise.all([
        verifyAsync("--source", source, other),
        verifyAsync("--source", source, dirty),
        verifyAsync(bundle),
        verifyAsync(noAmd64),
    ]);
    assertRefused(rOther, `was built from ${"f".repeat(40)}, not the release source ${source}`);
    assertRefused(rDirty, "was built from a modified tree");
    assertRefused(rNoBuildkit, "does not declare the buildkit capability");
    assertRefused(rNoAmd64, "does not declare the platform-linux-amd64 capability");
});

// Deduplicated release tarball: Micropod.app + relative bin/ symlinks.
function dedupTarball(dir, mutate = () => {}) {
    const tree = join(dir, "tree");
    app(tree);
    mkdirSync(join(tree, "bin"), { recursive: true });
    symlinkSync("../Micropod.app/Contents/MacOS/micropod-cli", join(tree, "bin/micropod"));
    symlinkSync("../Micropod.app/Contents/MacOS/MicropodMCP", join(tree, "bin/micropod-mcp"));
    mutate(tree);
    const archive = join(dir, "Micropod.9.9.9.tgz");
    const members = ["Micropod.app", "bin", "micropod-vmm"].filter((m) => existsSync(join(tree, m)));
    run("tar", ["-czf", archive, "-C", tree, ...members]);
    return archive;
}

// Legacy flat release tarball: the app plus the same runtime flat beside the CLI.
function tarball(dir, mutate = () => {}) {
    const tree = join(dir, "tree");
    app(tree);
    payload(tree, tree);
    mutate(tree);
    const archive = join(dir, "Micropod.9.9.9.tgz");
    const members = ["Micropod.app", "micropod-vmm", "vmlinux-hvf", "mp-hvf-init.cpio", "micropod-oci-tools"].filter((member) => existsSync(join(tree, member)));
    run("tar", ["-czf", archive, "-C", tree, ...members]);
    return archive;
}

test("the deduplicated tarball verifies Micropod.app and bin/ symlinks and refuses root duplicates", async () => {
    const good = dedupTarball(fresh("dedup"));
    const badLink = dedupTarball(fresh("dedup-bad-link"), (tree) => {
        rmSync(join(tree, "bin/micropod"));
        symlinkSync("/tmp/elsewhere", join(tree, "bin/micropod"));
    });
    const dup = dedupTarball(fresh("dedup-dup"), (tree) => {
        copyFileSync(join(tree, "Micropod.app/Contents/MacOS/micropod-vmm"), join(tree, "micropod-vmm"));
    });
    const [rGood, rBadLink, rDup] = await Promise.all([
        verifyAsync("--source", source, good),
        verifyAsync(badLink),
        verifyAsync(dup),
    ]);
    assert.equal(rGood.status, 0);
    assertRefused(rBadLink, "bin/micropod points to");
    assertRefused(rDup, "unexpectedly duplicates micropod-vmm at root");
});

test("the legacy flat tarball carries the runtime too, identical to the app's copy", async () => {
    const good = tarball(fresh("tgz"));
    const missing = tarball(fresh("tgz-missing"), (tree) => rmSync(join(tree, "vmlinux-hvf")));
    const appMissing = tarball(fresh("tgz-app-missing"), (tree) => rmSync(join(tree, "Micropod.app/Contents/Resources/micropod-oci-tools/runner/bin/job")));
    const differs = tarball(fresh("tgz-differs"), (tree) => writeFileSync(join(tree, "mp-hvf-init.cpio"), Buffer.concat([initrd(), Buffer.from("x")])));
    const [rGood, rMissing, rAppMissing, rDiffers] = await Promise.all([
        verifyAsync("--source", source, good),
        verifyAsync(missing),
        verifyAsync(appMissing),
        verifyAsync(differs),
    ]);
    assert.equal(rGood.status, 0);
    assertRefused(rMissing, "Micropod.9.9.9.tgz: HVF asset vmlinux-hvf is missing");
    assertRefused(rAppMissing, "Micropod.9.9.9.tgz: Micropod.app: HVF asset micropod-oci-tools/runner/bin/job is missing");
    assertRefused(rDiffers, "the standalone mp-hvf-init.cpio differs from the app's copy");
});

const noHdiutil = () => spawnSync("hdiutil", ["help"]).status === null;

function makeDMG(name, mutate = () => {}) {
    const dir = fresh(name);
    const staging = join(dir, "staging");
    mutate(app(staging));
    const dmg = join(dir, "Micropod.dmg");
    run("hdiutil", ["create", "-quiet", "-volname", "Micropod", "-srcfolder", staging, "-ov", "-format", "UDZO", dmg]);
    return dmg;
}
let completeDMG;
const aCompleteDMG = () => (completeDMG ??= makeDMG("dmg"));

// The disk images of these tests that are still attached: none once the
// verifier has exited, however it went.
function stillAttached() {
    return run("hdiutil", ["info"]).stdout.split("\n").filter((line) => line.startsWith("image-path") && line.includes(basename(scratch)));
}

// A PATH whose hdiutil refuses the first `refusals` attaches as a busy one
// does, after mounting the volume anyway for the first `mounting` of them,
// and whose sleep returns at once. calls() lists the attaches and sleeps.
function flakyHdiutil(name, refusals, mounting = 0) {
    const dir = fresh(name);
    file(join(dir, "hdiutil"), `#!/bin/bash
if [ "$1" = attach ]; then
    calls="$(dirname "$0")/calls"
    echo attach >>"$calls"
    n=$(grep -c '^attach$' "$calls")
    if [ "$n" -le ${refusals} ]; then
        if [ "$n" -le ${mounting} ]; then /usr/bin/hdiutil "$@" >/dev/null 2>&1; fi
        echo "hdiutil: attach failed - Resource busy" >&2
        exit 1
    fi
fi
exec /usr/bin/hdiutil "$@"
`, 0o755);
    file(join(dir, "sleep"), `#!/bin/sh\necho "sleep $1" >>"$(dirname "$0")/calls"\n`, 0o755);
    return {
        env: { PATH: `${dir}:${process.env.PATH}` },
        calls: () => readFileSync(join(dir, "calls"), "utf8").trim().split("\n"),
    };
}

test("a DMG is checked through a read-only attach, and detached", (t) => {
    if (noHdiutil()) return t.skip("hdiutil is unavailable");
    assert.equal(verify(aCompleteDMG()).status, 0);
    assert.deepEqual(stillAttached(), []);
    assertRefused(verify(makeDMG("dmg-missing", (bundle) => rmSync(join(bundle, "Contents/MacOS/micropod-vmm")))), "Micropod.dmg: HVF asset micropod-vmm is missing");
    assert.deepEqual(stillAttached(), []);
});

test("a DMG attach that hdiutil refuses for a while is tried again", (t) => {
    if (noHdiutil()) return t.skip("hdiutil is unavailable");
    const hdiutil = flakyHdiutil("busy", 2, 1);
    const result = verifyWith(hdiutil.env, aCompleteDMG());
    assert.equal(result.status, 0, result.stderr);
    assert.ok(result.stderr.includes("Micropod.dmg: attach attempt 1 of 5 failed (hdiutil: attach failed - Resource busy); trying again in 1s"), result.stderr);
    assert.deepEqual(hdiutil.calls(), ["attach", "sleep 1", "attach", "sleep 2", "attach"]);
    assert.deepEqual(stillAttached(), []);
});

test("a DMG that never attaches fails closed with hdiutil's reason, and nothing stays attached", (t) => {
    if (noHdiutil()) return t.skip("hdiutil is unavailable");
    const busy = flakyHdiutil("never", 99, 1);
    assertRefused(verifyWith(busy.env, aCompleteDMG()),
        "Micropod.dmg: could not attach", "hdiutil: attach failed - Resource busy (attempt 5 of 5)");
    assert.deepEqual(busy.calls(), ["attach", "sleep 1", "attach", "sleep 2", "attach", "sleep 3", "attach", "sleep 4", "attach"]);
    assert.deepEqual(stillAttached(), []);

    // A file that is no disk image is refused at once.
    const bogus = join(fresh("not-a-dmg"), "Micropod.dmg");
    writeFileSync(bogus, "not a disk image");
    const once = flakyHdiutil("not-a-dmg-hdiutil", 0);
    assertRefused(verifyWith(once.env, bogus), "Micropod.dmg: could not attach", "hdiutil: attach failed");
    assert.deepEqual(once.calls(), ["attach"]);
});

test("usage errors and unknown targets never pass", () => {
    assert.equal(verify().status, 2);
    assert.equal(verify("--source", "master", app(fresh("usage"))).status, 2);
    assert.equal(verify("--source").status, 2);
    assertRefused(verify(join(scratch, "Micropod.zip")), "not an .app, .dmg or .tgz release target");
    assertRefused(verify(join(scratch, "absent.dmg")), "no disk image at");
});

// The release path runs the verifier with no skip: packaging, the DMG and
// the published tarball all go through it.
test("release packaging, the DMG build and the release workflow require the HVF payload", () => {
    // Each file by its literal path: scripts/ci_changes.test.mjs checks that macos-scripts' inputs list them.
    const has = (text, fragment, where) => assert.ok(text.includes(fragment), `${where} lacks ${fragment}`);
    const lacks = (text, pattern, where) => assert.ok(!pattern.test(text), `${where} still matches ${pattern}`);
    has(readFileSync(join(repo, "scripts/package_app.sh"), "utf8"), "bash scripts/verify_release_payload.sh", "package_app.sh");
    const makeDMG = readFileSync(join(repo, "scripts/make_dmg.sh"), "utf8");
    has(makeDMG, 'verify_release_payload.sh" "$APP"', "make_dmg.sh");
    has(makeDMG, 'verify_release_payload.sh" --developer-id "$APP"', "make_dmg.sh");
    const workflow = readFileSync(join(repo, ".github/workflows/release.yml"), "utf8");
    const step = (name, next) => {
        const start = workflow.indexOf(`- name: ${name}`);
        const end = workflow.indexOf(`- name: ${next}`, start);
        assert.ok(start >= 0 && end > start, `release.yml has no "${name}" step before "${next}"`);
        return workflow.slice(start, end);
    };
    lacks(step("Fetch qualified native runtime", "Build + package app"), /exit 0/, "the HVF fetch step");
    has(workflow, 'verify_release_payload.sh --developer-id --source "$GITHUB_SHA"', "release.yml");
    has(workflow, "node --test scripts/verify_release_payload.test.mjs", "release.yml");
    const repack = step("Repack tarball with signed binaries", "Upload release assets");
    lacks(repack, /if \[ -[fe] "\$bundle\/(MacOS\/\$helper|Resources\/\$resource|MacOS\/micropod-vmm)"/, "the tarball repack");
    has(repack, 'verify_release_payload.sh --developer-id --source "$GITHUB_SHA"', "the tarball repack");
});
