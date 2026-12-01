import assert from "node:assert/strict";
import { test } from "node:test";
import { createHash } from "node:crypto";
import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { appcastSignature, buildRecord, channelOf } from "./write_qualified_record.mjs";
import { updateAppcast } from "./update_appcast.mjs";
import { publicationOptions, verifyAssets } from "./verify_qualified_release.mjs";

const source = "c".repeat(40);
const signature = Buffer.alloc(64, 7).toString("base64");
const sha = (bytes) => createHash("sha256").update(bytes).digest("hex");

/// A qualified draft of `version` as release.yml's qualification leaves it:
/// assets on disk, the GitHub release object and its qualification run.
function draft(directory, version = "0.14.2", { floor = null, gate = false } = {}) {
    const files = {};
    const write = (name, bytes) => { writeFileSync(join(directory, name), bytes); files[name] = Buffer.from(bytes); };
    const dmg = Buffer.from(`dmg ${version}`);
    write("Micropod.dmg", dmg);
    write("Micropod.dmg.sha256", `${sha(dmg)}  Micropod.dmg\n`);
    const app = join(directory, "tree/Micropod.app/Contents/Resources");
    mkdirSync(app, { recursive: true });
    writeFileSync(join(app, "runtime-components.json"), JSON.stringify({ version, ...(floor ? { securityFloor: floor } : {}) }));
    execFileSync("tar", ["-czf", join(directory, `Micropod.${version}.tgz`), "-C", join(directory, "tree"), "Micropod.app"]);
    rmSync(join(directory, "tree"), { recursive: true });
    files[`Micropod.${version}.tgz`] = readFileSync(join(directory, `Micropod.${version}.tgz`));
    write(`Micropod.${version}.tgz.sha256`, "x\n");
    write("qualification-source.txt", `${source}\n${gate ? "gate-security-floor=0.14.2\n" : ""}`);
    write("release-manifest.json", JSON.stringify({
        schema: 1, version, sourceRevision: source,
        artifacts: { dmg: { edSignature: signature, size: dmg.length, sha256: sha(dmg) } },
    }));
    write("release-manifest.json.sig", "sig");
    write("qualification-appcast.xml", updateAppcast(readFileSync(new URL("../landing/qualification-appcast.xml", import.meta.url), "utf8"), {
        version, url: `https://github.com/castlemilk/micropod/releases/download/v${version}/Micropod.dmg`,
        signature, length: String(dmg.length), source, "minimum-update-version": "0.13.6", "workload-protocol": "1",
    }));
    let id = 1000;
    const release = {
        id: 42, tag_name: `v${version}`, target_commitish: source, draft: true, prerelease: false,
        assets: Object.entries(files).map(([name, bytes]) => ({ name, id: id++, size: bytes.length, digest: `sha256:${sha(bytes)}`, state: "uploaded" })),
    };
    const run = { id: 7, head_sha: source, event: "workflow_dispatch", path: ".github/workflows/release.yml", status: "completed", conclusion: "success" };
    return { release, run };
}

function inTemp(body) {
    const directory = mkdtempSync(join(tmpdir(), "micropod-record-test-"));
    try { return body(directory); } finally { rmSync(directory, { recursive: true }); }
}

test("a qualified draft yields the record publication accepts", () => inTemp((directory) => {
    const { release, run } = draft(directory, "0.14.2", { floor: "0.14.2" });
    const record = buildRecord({ release, run, directory, policy: "workload-preserving-candidate" });
    assert.equal(record.tag, "v0.14.2");
    assert.equal(record.source, source);
    assert.equal(record.releaseID, 42);
    assert.equal(record.qualificationRun, 7);
    assert.equal(record.workloadProtocol, 1);
    assert.equal(record.minimumUpdaterVersion, "0.13.6");
    assert.equal(record.sparkleSignature, signature);
    assert.equal(record.runtimeComponentsSecurityFloor, "0.14.2");
    assert.deepEqual(Object.keys(record.assets), release.assets.map((a) => a.name).sort());
    assert.equal(channelOf(record.policy), "qualification");
    // Everything the publisher verifies holds, short of the release key.
    assert.throws(() => verifyAssets(record, directory), /Sparkle signature/);
    const feed = publicationOptions(record, "qualification");
    assert.equal(feed.url, "https://github.com/castlemilk/micropod/releases/download/v0.14.2/Micropod.dmg");
}));

test("a release without a floor reviews null, and informational records carry no workload fields", () => inTemp((directory) => {
    const { release, run } = draft(directory);
    const record = buildRecord({ release, run, directory, policy: "informational" });
    assert.equal(record.runtimeComponentsSecurityFloor, null);
    assert.equal(record.workloadProtocol, undefined);
    assert.equal(channelOf(record.policy), "stable");
}));

test("a tag build, a gate draft, a foreign run or changed bytes yield no record", () => inTemp((directory) => {
    const { release, run } = draft(directory);
    const tagBuild = { ...release, assets: release.assets.filter((a) => !a.name.startsWith("qualification-")) };
    assert.throws(() => buildRecord({ release: tagBuild, run, directory, policy: "workload-preserving-candidate" }), /tag build reaches no feed/);
    for (const [key, value] of [["head_sha", "d".repeat(40)], ["event", "push"], ["conclusion", "failure"]]) {
        assert.throws(() => buildRecord({ release, run: { ...run, [key]: value }, directory, policy: "workload-preserving-candidate" }), /not the successful/);
    }
    assert.throws(() => buildRecord({ release: { ...release, target_commitish: "master" }, run, directory, policy: "informational" }), /targets master/);
    writeFileSync(join(directory, "Micropod.dmg"), "tampered");
    assert.throws(() => buildRecord({ release, run, directory, policy: "informational" }), /not the release's asset/);
    assert.throws(() => buildRecord({ release, run, directory, policy: "stable" }), /unknown policy/);
}));

test("a draft built for the VM gate is refused", () => inTemp((directory) => {
    const { release, run } = draft(directory, "0.14.2", { gate: true });
    assert.throws(() => buildRecord({ release, run, directory, policy: "workload-preserving-candidate" }), /VM gate/);
}));

test("stable workload policies need their evidence, pinned by hash", () => inTemp((directory) => {
    const { release, run } = draft(directory);
    assert.throws(() => buildRecord({ release, run, directory, policy: "hvf-v1" }), /only with evidence/);
    const root = join(directory, "repo");
    mkdirSync(join(root, "docs/hvf-qualification"), { recursive: true });
    const proof = JSON.stringify({ schema: 1, source, targetVersion: "0.14.2", payloadVerified: true, smokePassed: true, upgradePassed: true, rollbackPassed: true });
    writeFileSync(join(root, "docs/hvf-qualification/v0.14.2.json"), proof);
    const record = buildRecord({ release, run, directory, policy: "hvf-v1", evidencePath: "docs/hvf-qualification/v0.14.2.json", root });
    assert.deepEqual(record.hvfQualification, { path: "docs/hvf-qualification/v0.14.2.json", sha256: sha(Buffer.from(proof)) });
    assert.throws(() => buildRecord({ release, run, directory, policy: "informational", evidencePath: "x", root }), /takes no evidence/);
}));

test("the signature comes from this version's appcast item only", () => {
    const xml = `<rss><channel><item><sparkle:version>0.14.2</sparkle:version><enclosure sparkle:edSignature="A"/></item>` +
        `<item><sparkle:version>0.14.20</sparkle:version><enclosure sparkle:edSignature="B"/></item></channel></rss>`;
    assert.equal(appcastSignature(xml, "0.14.2"), "A");
    assert.throws(() => appcastSignature(xml, "0.14.3"), /0 items/);
});
