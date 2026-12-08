import assert from "node:assert/strict";
import { test } from "node:test";
import { readFileSync, readdirSync, mkdtempSync, writeFileSync, rmSync, mkdirSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createHash } from "node:crypto";
import { updateAppcast } from "./update_appcast.mjs";
import { releasePolicy, validateMetadata, validateTag, verifyAssets, publicationOptions, updaterPolicy, admitsWorkloadManifest, qualificationSource, checkRuntimeComponentsFloor } from "./verify_qualified_release.mjs";

const base = readFileSync(new URL("../landing/appcast.xml", import.meta.url), "utf8");
const announcement = { version: "0.12.6", url: "https://github.com/castlemilk/micropod/releases/tag/v0.12.6", informational: true, pubDate: "Fri, 09 Oct 2026 08:00:00 GMT" };
const manifest = JSON.parse(readFileSync(new URL("../docs/qualified-releases/v0.12.6.json", import.meta.url), "utf8"));
const release = () => ({
    id: manifest.releaseID, tag_name: manifest.tag, target_commitish: manifest.source,
    draft: true, prerelease: false,
    assets: Object.entries(manifest.assets).map(([name, a]) => ({ name, id: a.id, size: a.size, digest: `sha256:${a.sha256}`, state: "uploaded" }))
});
test("announcement has no payload and retains historical releases", () => {
    const result = updateAppcast(base, announcement);
    const item = result.match(/<item>[\s\S]*?<\/item>/)[0];
    assert.match(item, /<sparkle:version>0\.12\.6<\/sparkle:version>/);
    assert.match(item, /<sparkle:informationalUpdate\s*\/>/);
    assert.match(item, /<link>https:\/\/github.com\/castlemilk\/micropod\/releases\/tag\/v0.12.6<\/link>/);
    assert.doesNotMatch(item, /enclosure|edSignature|length=|sparkle:deltas/);
    assert.equal(result.match(/<enclosure\b/g).length, base.match(/<enclosure\b/g).length);
    assert.equal(updateAppcast(result, announcement), result);
});
test("refuses conversion based on authoritative version even if title changes", () => {
    const result = updateAppcast(base, announcement).replace("<title>Version 0.12.6</title>", "<title>Cache fix</title>");
    assert.throws(() => updateAppcast(result, { version: "0.12.6", url: announcement.url, signature: "AAAA", length: 1 }), /cannot turn/);
});
test("rejects duplicate, malformed and ambiguous policy before writing", () => {
    const item = updateAppcast(base, announcement).match(/<item>[\s\S]*?<\/item>/)[0];
    assert.throws(() => updateAppcast(base.replace("</channel>", item + item + "</channel>"), announcement), /duplicate/);
    assert.throws(() => updateAppcast(base.replace("</rss>", ""), announcement), /no element found/);
    assert.throws(() => updateAppcast(base.replace("<sparkle:version>0.12.2", "<sparkle:version>0.12.1"), announcement), /duplicate/);
    assert.throws(() => updateAppcast(base.replace("<item>", "<item><sparkle:version>0.12.6</sparkle:version>"), announcement), /ambiguous/);
});
test("alternate namespace prefixes and comments cannot bypass policy", () => {
    const result = updateAppcast(base, announcement);
    const alternate = result.replaceAll("sparkle:", "s:").replace("xmlns:sparkle=", "xmlns:s=");
    const installable = { version: "0.12.6", url: announcement.url, signature: "AAAA", length: 1 };
    assert.throws(() => updateAppcast(alternate, installable), /cannot turn/);
    const updated = updateAppcast(alternate, announcement);
    assert.equal(updated.match(/<sparkle:version>0.12.6<\/sparkle:version>/g).length, 1);
    const comment = "<!-- <sparkle:version>0.12.6</sparkle:version><enclosure/> -->";
    assert.throws(() => updateAppcast(result.replace("</item>", comment + "</item>"), installable), /cannot turn/);
    const encoded = result.replace("<sparkle:version>0.12.6", "<sparkle:version>0.12&#46;6");
    assert.throws(() => updateAppcast(encoded, installable), /cannot turn/);
});
test("announcement rejects payload arguments, unsafe links and invalid versions", () => {
    for (const options of [
        { signature: "AAAA" }, { length: 1 }, { url: "https://github.com/castlemilk/micropod/releases/download/v0.12.6/Micropod.dmg" },
        { url: "http://github.com/castlemilk/micropod/releases/tag/v0.12.6" }, { version: "../v0.12.6" }
    ]) assert.throws(() => updateAppcast(base, { ...announcement, ...options }));
});
test("ordinary signed release compatibility and XML escaping", () => {
    const result = updateAppcast(base, { version: "1.0.0", url: "https://example.org/app?x=1&y=2", signature: "AAAA", length: 2 });
    assert.match(result, /url="https:\/\/example.org\/app\?x=1&amp;y=2"/);
    assert.match(result, /sparkle:edSignature="AAAA"/);
});
test("qualified detection fails safe for incomplete qualification markers", () => {
    assert.equal(releasePolicy(release()), "qualified");
    assert.equal(releasePolicy({ assets: [{ name: "qualification-source.txt" }] }), "qualified");
    assert.equal(releasePolicy({ assets: [{ name: "Micropod.dmg" }] }), "installable");
    assert.throws(() => releasePolicy({}));
});
test("metadata pins source and every immutable asset field", () => {
    validateMetadata(release(), manifest);
    const published = release(); published.draft = false; validateMetadata(published, manifest);
    for (const [key, value] of [["id", 1], ["tag_name", "v0.12.5"], ["target_commitish", "master"], ["prerelease", true], ["draft", undefined]]) {
        const altered = release(); altered[key] = value; assert.throws(() => validateMetadata(altered, manifest));
    }
    for (let index = 0; index < release().assets.length; index++) {
        for (const [key, value] of [["id", 1], ["size", 1], ["digest", null], ["state", "new"], ["name", "other"]]) {
            const altered = release(); altered.assets[index][key] = value;
            assert.throws(() => validateMetadata(altered, manifest));
        }
    }
    for (const mutate of [(r) => r.assets.pop(), (r) => r.assets.push(r.assets[0]), (r) => r.assets[1] = r.assets[0]]) {
        const altered = release(); mutate(altered); assert.throws(() => validateMetadata(altered, manifest));
    }
});
test("absent draft tag allowed; published and existing tags pin exact source", () => {
    validateTag("", manifest);
    assert.throws(() => validateTag("", manifest, true), /missing/);
    validateTag(`${manifest.source}\trefs/tags/${manifest.tag}\n`, manifest, true);
    validateTag(`${"0".repeat(40)}\trefs/tags/${manifest.tag}\n${manifest.source}\trefs/tags/${manifest.tag}^{}\n`, manifest, true);
    assert.throws(() => validateTag(`${"0".repeat(40)}\trefs/tags/${manifest.tag}\n`, manifest), /qualified source/);
    assert.throws(() => validateTag(`${manifest.source}\trefs/tags/v9.9.9\n`, manifest), /unexpected/);
});
// A tarball shaped like the release's, optionally with a runtime component
// manifest (castlemilk/micropod#178).
// `dot` archives "./Micropod.app/..."; `at` puts the manifest elsewhere,
// `copies` adds more of it and `twice` archives the app under both spellings.
function frozenTarball(directory, name, components, { dot = false, at = "Micropod.app/Contents/Resources", copies = [], twice = false } = {}) {
    const root = join(directory, "tree");
    mkdirSync(join(root, "Micropod.app/Contents/Resources"), { recursive: true });
    writeFileSync(join(root, "micropod"), "cli");
    for (const place of components ? [at, ...copies] : []) {
        mkdirSync(join(root, place), { recursive: true });
        writeFileSync(join(root, place, "runtime-components.json"), JSON.stringify(components));
    }
    const top = [...new Set(["Micropod.app", "micropod", ...[at, ...copies].map((place) => place.split("/")[0])])];
    const made = spawnSync("tar", ["-czf", join(directory, name), "-C", root, ...top.map((entry) => (dot ? "./" : "") + entry),
        ...(twice ? ["./Micropod.app"] : [])]);
    assert.equal(made.status, 0, String(made.stderr));
    rmSync(root, { recursive: true });
    return readFileSync(join(directory, name));
}
// Fixture assets for `record`, with the given tarball contents and source
// file; returns the record with sizes and digests matching them.
function stage(directory, record, { components = null, source = record.source + "\n", layout = {} } = {}) {
    const small = structuredClone(record);
    for (const [name, spec] of Object.entries(small.assets)) {
        let bytes = Buffer.from(name);
        if (name === "qualification-source.txt") bytes = Buffer.from(source);
        if (name === "Micropod.dmg.sha256") bytes = Buffer.from(small.assets["Micropod.dmg"].sha256 + "  Micropod.dmg\n");
        if (name === `Micropod.${small.tag.slice(1)}.tgz`) bytes = frozenTarball(directory, name, components, layout);
        spec.size = bytes.length; spec.sha256 = createHash("sha256").update(bytes).digest("hex");
        writeFileSync(join(directory, name), bytes);
    }
    return small;
}
test("byte verification rejects tampering and an otherwise matching unsigned DMG", () => {
    const directory = mkdtempSync(join(tmpdir(), "micropod-publication-test-"));
    try {
        const small = stage(directory, manifest);
        assert.throws(() => verifyAssets(small, directory), /Sparkle signature/);
        writeFileSync(join(directory, "Micropod.dmg"), "tampered");
        assert.throws(() => verifyAssets(small, directory), /bytes changed/);
    } finally { rmSync(directory, { recursive: true }); }
});
// F1: the shipped runtime security floor must be the reviewed one, and a
// draft built with the VM gate's floor is never published.
test("publication checks the frozen runtime security floor and refuses gate-floor drafts", () => {
    const directory = mkdtempSync(join(tmpdir(), "micropod-publication-floor-"));
    const record = { ...manifest, tag: "v0.14.0", assets: Object.fromEntries(Object.entries(manifest.assets).map(([name, spec]) =>
        [name.replace(/^Micropod\.[0-9.]+\.tgz$/, "Micropod.0.14.0.tgz"), spec])) };
    const components = (securityFloor) => ({ version: "0.14.0", ...(securityFloor ? { securityFloor } : {}) });
    try {
        // Reviewed and shipped agree: everything before the signature passes.
        let staged = stage(directory, { ...record, runtimeComponentsSecurityFloor: "0.14.0" }, { components: components("0.14.0") });
        assert.throws(() => verifyAssets(staged, directory), /Sparkle signature/);
        staged = stage(directory, { ...record, runtimeComponentsSecurityFloor: null }, { components: components(null) });
        assert.throws(() => verifyAssets(staged, directory), /Sparkle signature/);
        // A floor nobody reviewed, a different one, or none reviewed at all.
        staged = stage(directory, { ...record, runtimeComponentsSecurityFloor: null }, { components: components("0.14.0") });
        assert.throws(() => verifyAssets(staged, directory), /not the reviewed null/);
        staged = stage(directory, { ...record, runtimeComponentsSecurityFloor: "0.13.10" }, { components: components("0.14.0") });
        assert.throws(() => verifyAssets(staged, directory), /not the reviewed 0.13.10/);
        staged = stage(directory, record, { components: components(null) });
        assert.throws(() => verifyAssets(staged, directory), /was not reviewed/);
        // A draft whose qualification recorded a gate floor, whatever it ships.
        staged = stage(directory, { ...record, runtimeComponentsSecurityFloor: "0.14.0" },
            { components: components("0.14.0"), source: `${record.source}\ngate-security-floor=0.14.0\n` });
        assert.throws(() => verifyAssets(staged, directory), /VM-gate security floor/);
        // "./Micropod.app/..." is the same member.
        staged = stage(directory, { ...record, runtimeComponentsSecurityFloor: "0.14.0" },
            { components: components("0.14.0"), layout: { dot: true } });
        assert.throws(() => verifyAssets(staged, directory), /Sparkle signature/);
        // From #178 on, a missing, misplaced or duplicated manifest fails closed.
        staged = stage(directory, { ...record, runtimeComponentsSecurityFloor: null });
        assert.throws(() => verifyAssets(staged, directory), /must ship/);
        staged = stage(directory, { ...record, runtimeComponentsSecurityFloor: null },
            { components: components(null), layout: { at: "Micropod.app/Contents" } });
        assert.throws(() => verifyAssets(staged, directory), /unexpected path/);
        staged = stage(directory, { ...record, runtimeComponentsSecurityFloor: null },
            { components: components(null), layout: { copies: ["extra/Micropod.app/Contents/Resources"] } });
        assert.throws(() => verifyAssets(staged, directory), /unexpected path/);
        staged = stage(directory, { ...record, runtimeComponentsSecurityFloor: null },
            { components: components(null), layout: { twice: true } });
        assert.throws(() => verifyAssets(staged, directory), /more than one/);
        // A release that predates the manifest reviews no floor.
        const older = { ...record, tag: "v0.13.9", assets: Object.fromEntries(Object.entries(record.assets).map(([name, spec]) =>
            [name.replace(/^Micropod\.[0-9.]+\.tgz$/, "Micropod.0.13.9.tgz"), spec])) };
        staged = stage(directory, older);
        assert.throws(() => verifyAssets(staged, directory), /Sparkle signature/);
        staged = stage(directory, { ...older, runtimeComponentsSecurityFloor: "0.13.9" });
        assert.throws(() => verifyAssets(staged, directory), /no runtime component manifest/);
    } finally { rmSync(directory, { recursive: true }); }
    // A floor above the release, or another release's manifest.
    assert.throws(() => checkRuntimeComponentsFloor({ tag: "v0.14.0", runtimeComponentsSecurityFloor: "0.15.0" },
        { version: "0.14.0", securityFloor: "0.15.0" }), /above its release/);
    assert.throws(() => checkRuntimeComponentsFloor({ tag: "v0.14.0", runtimeComponentsSecurityFloor: null },
        { version: "0.13.10" }), /another release/);
    assert.deepEqual(qualificationSource(`${"a".repeat(40)}\n`), { source: "a".repeat(40), gateSecurityFloor: null });
    assert.throws(() => qualificationSource(`${"a".repeat(40)}\nfloor=1.0.0\n`), /unknown qualification source field/);
});

test("workload candidates remain off the stable feed and carry exact compatibility/source", () => {
    const candidate = { ...manifest, tag: "v0.13.7", policy: "workload-preserving-candidate", workloadProtocol: 1, minimumUpdaterVersion: "0.13.6" };
    assert.throws(() => publicationOptions(candidate, "stable"), /cannot enter/);
    const options = publicationOptions(candidate, "qualification");
    const xml = updateAppcast(base, options);
    assert.match(xml, /<sparkle:minimumUpdateVersion>0.13.6<\/sparkle:minimumUpdateVersion>/);
    assert.match(xml, new RegExp(`micropodSourceRevision="${manifest.source}"`));
    assert.match(xml, /micropodWorkloadProtocol="1"/);
    assert.throws(() => publicationOptions({ ...candidate, workloadProtocol: 2 }, "qualification"), /unsupported/);
    assert.throws(() => publicationOptions({ ...candidate, minimumUpdaterVersion: "0.13.0" }, "qualification"), /unsupported/);
    assert.throws(() => updateAppcast(base, { ...options, "minimum-update-version": "0.12.7" }), /compatibility/);
    assert.throws(() => updateAppcast(base, { ...options, source: "master" }), /source/);
});

test("one updater policy file supplies the floor and protocol", () => {
    const policy = JSON.parse(readFileSync(new URL("../release/updater-policy.json", import.meta.url), "utf8"));
    assert.deepEqual(updaterPolicy(), policy);
    assert.equal(policy.schema, 1);
    assert.match(policy.minimumUpdateVersion, /^\d+\.\d+\.\d+$/);
    assert.ok(Number.isInteger(policy.workloadProtocol) && policy.workloadProtocol >= 1);
    const directory = mkdtempSync(join(tmpdir(), "micropod-policy-test-"));
    try {
        for (const invalid of [{}, { ...policy, schema: 2 }, { ...policy, minimumUpdateVersion: "0.13" }, { ...policy, minimumUpdateVersion: "0.013.6" }, { ...policy, workloadProtocol: "1" }, { ...policy, workloadProtocol: 0 }]) {
            writeFileSync(join(directory, "policy.json"), JSON.stringify(invalid));
            assert.throws(() => updaterPolicy(join(directory, "policy.json")), /policy|version/);
        }
    } finally { rmSync(directory, { recursive: true }); }
});

test("workload floors at or above the policy publish; lower floors and other protocols do not", () => {
    const policy = { schema: 1, minimumUpdateVersion: "0.13.6", workloadProtocol: 1 };
    const workload = (tag, minimumUpdaterVersion, workloadProtocol = 1) => ({ tag, minimumUpdaterVersion, workloadProtocol });
    assert.equal(admitsWorkloadManifest(workload("v0.13.9", "0.13.6"), policy), true);
    // A later, higher floor stays publishable rather than stranding the manifest.
    assert.equal(admitsWorkloadManifest(workload("v0.14.1", "0.14.0"), policy), true);
    assert.equal(admitsWorkloadManifest(workload("v0.13.10", "0.13.10"), policy), true);
    for (const rejected of [
        workload("v0.13.9", "0.13.5"), workload("v0.13.9", "0.13.3"), workload("v0.13.9", "0.9.99"),
        workload("v0.13.9", "0.14.0"), workload("v0.13.9", "0.13"), workload("v0.13.9", undefined),
        // Released apps compare the floor as an exact string: no leading zeros.
        workload("v0.13.9", "0.013.6"), workload("v0.13.9", "0.13.06"), workload("v0.13.9", "00.13.6"),
        workload("v0.13.9", "0.13.6", 2), workload("v0.13.9", "0.13.6", "1")
    ]) assert.equal(admitsWorkloadManifest(rejected, policy), false, JSON.stringify(rejected));
});

test("appcast workload items carry the policy floor and protocol together", () => {
    const item = { version: "0.13.9", url: "https://github.com/castlemilk/micropod/releases/download/v0.13.9/Micropod.dmg", signature: "AAAA", length: 2, source: manifest.source };
    const xml = updateAppcast(base, { ...item, "minimum-update-version": "0.13.6", "workload-protocol": "1" });
    const entry = xml.match(/<item>[\s\S]*?<\/item>/)[0];
    assert.match(entry, /<sparkle:minimumUpdateVersion>0.13.6<\/sparkle:minimumUpdateVersion>/);
    assert.match(entry, /micropodWorkloadProtocol="1"/);
    // The CLI passes strings and the publisher passes manifest numbers.
    assert.equal(updateAppcast(base, { ...item, "minimum-update-version": "0.13.6", "workload-protocol": 1 }).includes('micropodWorkloadProtocol="1"'), true);
    assert.match(updateAppcast(base, { ...item, "minimum-update-version": "0.13.7", "workload-protocol": 1 }), /<sparkle:minimumUpdateVersion>0.13.7</);
    for (const [options, message] of [
        [{ "minimum-update-version": "0.13.6" }, /both/],
        [{ "workload-protocol": 1 }, /both/],
        [{ "minimum-update-version": "0.13.5", "workload-protocol": 1 }, /compatibility/],
        [{ "minimum-update-version": "0.13.10", "workload-protocol": 1 }, /compatibility/],
        [{ "minimum-update-version": "0.13", "workload-protocol": 1 }, /compatibility/],
        [{ "minimum-update-version": "0.013.6", "workload-protocol": 1 }, /compatibility/],
        [{ "minimum-update-version": "0.13.6", "workload-protocol": 2 }, /protocol/],
        [{ "minimum-update-version": "0.13.6", "workload-protocol": "01" }, /protocol/],
        [{ "minimum-update-version": "0.13.6", "workload-protocol": true }, /protocol/]
    ]) assert.throws(() => updateAppcast(base, { ...item, ...options }), message, JSON.stringify(options));
});

// The publisher reads docs/qualified-releases/vX.Y.Z.json only. An unpublished
// manifest there must still be publishable; one the policy has outgrown moves
// to archive/, which is kept as a record and never read. Raising the floor
// never forces deleting the record of a release that a feed already carries.
test("live workload manifests can publish; archived ones are records the publisher never reads", () => {
    const directory = new URL("../docs/qualified-releases/", import.meta.url);
    const feeds = ["../landing/appcast.xml", "../landing/qualification-appcast.xml"]
        .map((path) => readFileSync(new URL(path, import.meta.url), "utf8")).join("\n");
    const published = (tag) => feeds.includes(`<sparkle:version>${tag.slice(1)}</sparkle:version>`);
    for (const name of readdirSync(directory).filter((entry) => entry.endsWith(".json"))) {
        const frozen = JSON.parse(readFileSync(new URL(name, directory), "utf8"));
        assert.equal(`${frozen.tag}.json`, name);
        if (frozen.policy === "informational" || published(frozen.tag)) continue;
        assert.ok(admitsWorkloadManifest(frozen), `${name} can never publish: move it to archive/ or requalify under the current policy`);
    }
    const archive = new URL("archive/", directory);
    const archived = readdirSync(archive).filter((entry) => entry.endsWith(".json"));
    assert.deepEqual(archived.sort(), ["v0.13.0", "v0.13.1", "v0.13.2", "v0.13.3", "v0.13.4", "v0.13.5"].map((tag) => `${tag}.json`));
    for (const name of archived) {
        assert.equal(`${JSON.parse(readFileSync(new URL(name, archive), "utf8")).tag}.json`, name);
        assert.equal(readdirSync(directory).includes(name), false, `${name} is both live and archived`);
    }
    const workflow = readFileSync(new URL("../.github/workflows/release.yml", import.meta.url), "utf8");
    const reads = [...workflow.matchAll(/docs\/qualified-releases\/[^"\s]*/g)].map(([path]) => path);
    assert.ok(reads.length > 0);
    for (const path of reads) assert.equal(path, "docs/qualified-releases/$VERSION.json");
});

// Comments may cite history; executable workflow text names no version, so
// the updater policy and tool pins each have one home outside the workflow.
test("workflows contain no version literals", () => {
    const directory = new URL("../.github/workflows/", import.meta.url);
    for (const name of readdirSync(directory).filter((entry) => /\.ya?ml$/.test(entry))) {
        const lines = readFileSync(new URL(name, directory), "utf8").split("\n");
        lines.forEach((line, index) => {
            const code = line.replace(/^\s*#.*$/, "").replace(/\s#.*$/, "");
            assert.doesNotMatch(code, /(?<![\w.])\d+\.\d+\.\d+(?![\w.])/, `${name}:${index + 1}: ${line.trim()}`);
        });
    }
});

function workflowJob(workflow, name) {
    const start = workflow.indexOf(`\n  ${name}:\n`);
    assert.ok(start >= 0, `missing job ${name}`);
    const next = workflow.slice(start + 1).search(/\n  [a-z][\w-]*:\n/);
    return next < 0 ? workflow.slice(start) : workflow.slice(start, start + 1 + next);
}
function workflowStep(job, name) {
    const start = job.indexOf(`- name: ${name}\n`);
    assert.ok(start >= 0, `missing step ${name}`);
    const next = job.slice(start + 1).indexOf("\n      - ");
    return next < 0 ? job.slice(start) : job.slice(start, start + 1 + next);
}

test("both publication jobs use the dispatch commit even after approval waits", () => {
    const workflow = readFileSync(new URL("../.github/workflows/release.yml", import.meta.url), "utf8");
    for (const name of ["qualified-payload", "publish-qualified"]) {
        const job = workflowJob(workflow, name);
        const checkout = job.slice(job.indexOf("- uses: actions/checkout@"), job.indexOf("\n      - name:"));
        assert.ok(checkout.startsWith("- uses: actions/checkout@"), `${name}: checkout not found`);
        assert.match(checkout, /^\s+ref: \$\{\{ github\.sha \}\}$/m, name);
        assert.match(job, /"\$\(git rev-parse HEAD\)" (?:=|!=) "\$GITHUB_SHA"/, name);
    }
    const publisher = workflowJob(workflow, "publish-qualified");
    assert.match(publisher, /^    environment: release-publication$/m);
    assert.match(publisher, /^    needs: \[publication-inputs, qualified-payload\]$/m);
    assert.match(publisher, /git fetch origin master\n\s+git reset --hard origin\/master/);
});

test("qualification reserves vX at master's head and returns unused reservations", () => {
    const workflow = readFileSync(new URL("../.github/workflows/release.yml", import.meta.url), "utf8");
    const release = workflowJob(workflow, "release");
    const reserve = workflowStep(release, "Reserve the release tag");
    assert.match(reserve, /if: github\.event_name == 'workflow_dispatch' && github\.ref == 'refs\/heads\/master'/);
    assert.match(reserve, /-f ref="refs\/tags\/\$ref" -f sha="\$GITHUB_SHA"/);
    assert.match(reserve, /reserve "\$VERSION"\n/);
    // An unpublished candidate never becomes a permanent Go module version.
    assert.doesNotMatch(release, /sdk\/go/);
    const cleanup = workflowStep(release, "Release an unused qualification tag");
    assert.match(cleanup, /if: \(failure\(\) \|\| cancelled\(\)\) && github\.event_name == 'workflow_dispatch' && github\.ref == 'refs\/heads\/master'/);
    assert.match(cleanup, /\[ "\$reserved_sha" = "\$GITHUB_SHA" \] \|\| exit 0\n\s+gh api --method DELETE "repos\/\$GITHUB_REPOSITORY\/git\/refs\/tags\/\$VERSION"/);
    // Any orphan at this source goes, whichever run reserved it.
    assert.doesNotMatch(workflow, /qualification-tag-reserved/);
    // Refs are created in two places only: vX at qualification, sdk/go/vX at publication.
    assert.equal([...workflow.matchAll(/--method POST "repos\/\$GITHUB_REPOSITORY\/git\/refs"/g)].length, 2);
    assert.doesNotMatch(workflowJob(workflow, "publish-qualified"), /git tag|git push origin "?refs\/tags|-f ref="refs\/tags\/\$VERSION"/);
});

test("the Go module tag is created at the frozen source just before the release PATCH", () => {
    const workflow = readFileSync(new URL("../.github/workflows/release.yml", import.meta.url), "utf8");
    const publish = workflowJob(workflow, "publish-qualified");
    const promote = workflowStep(publish, "Promote the exact existing assets without a tag build");
    const create = promote.indexOf('-f ref="refs/tags/sdk/go/$VERSION" -f sha="$source"');
    assert.ok(create > 0);
    assert.ok(create < promote.indexOf("release_patch --field draft=false"));
    assert.match(promote, /GH_TOKEN="\$patch_token" gh api --method POST "repos\/\$GITHUB_REPOSITORY\/git\/refs" \\\n\s+-f ref="refs\/tags\/sdk\/go\/\$VERSION"/);
    assert.match(promote, /elif \[ "\$sdk_sha" != "\$source" \]; then\n\s+echo "::error::sdk\/go\/\$VERSION names/);
    const verify = workflowStep(publish, "Verify publication source and frozen qualification");
    assert.match(verify, /\[ "\$sdk_sha" != "\$source" \]; then\n\s+echo "::error::sdk\/go\/\$VERSION names/);
    // sdk/go/* never matches the v* tag trigger, so creating it starts no build.
    assert.match(workflow, /push:\n\s+tags: \["v\*"\]/);
});

test("the workflows token is an environment secret used only from master behind locked protection", () => {
    const workflow = readFileSync(new URL("../.github/workflows/release.yml", import.meta.url), "utf8");
    const publish = workflowJob(workflow, "publish-qualified");
    // Publication waits for the token canary and for the frozen payload's HVF
    // gate; neither of those jobs is given the environment or the token.
    assert.match(publish, /\n    needs: \[publication-inputs, qualified-payload\]\n/);
    assert.match(publish, /\n    environment: release-publication\n/);
    const payload = workflowJob(workflow, "qualified-payload");
    assert.match(payload, /\n    needs: publication-inputs\n/);
    assert.doesNotMatch(payload, /environment:|RELEASE_WORKFLOWS_TOKEN/);
    // The canary runs in a job without the environment.
    const inputs = workflowJob(workflow, "publication-inputs");
    assert.doesNotMatch(inputs, /environment:/);
    const canary = workflowStep(inputs, "Prove the workflows token exists only in its environment");
    assert.match(canary, /VISIBLE_OUTSIDE_ENVIRONMENT: \$\{\{ secrets\.RELEASE_WORKFLOWS_TOKEN != '' \}\}/);
    assert.match(canary, /if \[ "\$VISIBLE_OUTSIDE_ENVIRONMENT" != false \]; then\n\s+echo "::error::[^\n]*\n\s+exit 1/);
    const verify = workflowStep(publish, "Verify publication source and frozen qualification");
    const promote = workflowStep(publish, "Promote the exact existing assets without a tag build");
    // The value enters one step; elsewhere only its presence is read.
    assert.equal([...workflow.matchAll(/secrets\.RELEASE_WORKFLOWS_TOKEN/g)].length, 3);
    assert.match(verify, /WORKFLOWS_TOKEN_PRESENT: \$\{\{ secrets\.RELEASE_WORKFLOWS_TOKEN != '' \}\}/);
    assert.match(promote, /RELEASE_WORKFLOWS_TOKEN: \$\{\{ secrets\.RELEASE_WORKFLOWS_TOKEN \}\}/);
    // The first line of the promote script, so no repository script ever sees it.
    assert.match(promote, /run: \|\n\s+wt="\$\{RELEASE_WORKFLOWS_TOKEN:-\}"; unset RELEASE_WORKFLOWS_TOKEN\n/);
    const afterUnset = promote.slice(promote.indexOf("unset RELEASE_WORKFLOWS_TOKEN") + "unset RELEASE_WORKFLOWS_TOKEN".length);
    assert.doesNotMatch(afterUnset, /RELEASE_WORKFLOWS_TOKEN/);
    // Parity is decided for every pending update, tagged or not.
    assert.match(verify, /needs_update=\$draft/);
    assert.match(verify, /if \[ "\$needs_update" = true \]; then\n\s+parity=0\n\s+bash scripts\/release_workflow_parity\.sh "\$source"/);
    // Without the token the refusal stays readable; a tagless draft is never published with it.
    assert.match(verify, /if \[ "\$WORKFLOWS_TOKEN_PRESENT" != true \]; then\n\s+echo "::error::/);
    assert.ok(verify.indexOf("has no tag and its workflows differ") < verify.indexOf('"$WORKFLOWS_TOKEN_PRESENT" != true'));
    // Master only; reviewers that admins cannot bypass; one deployment branch policy, master.
    assert.match(verify, /\[ "\$GITHUB_REF" = refs\/heads\/master \] \|\|\n\s+\{ echo "::error::RELEASE_WORKFLOWS_TOKEN is used only for publication from master"/);
    assert.match(verify, /environments\/release-publication\/deployment-branch-policies/);
    for (const rule of [/any\(\.type == "required_reviewers"\)/, /\.can_admins_bypass == false/,
        /\.deployment_branch_policy\.custom_branch_policies == true/, /\.deployment_branch_policy\.protected_branches == false/,
        /\(\.branch_policies \| length\) == 1 and \.branch_policies\[0\]\.name == "master"/]) {
        assert.match(verify, rule);
    }
    assert.match(promote, /\[ -n "\$wt" \] && \[ "\$GITHUB_REF" = refs\/heads\/master \] \|\| exit 1/);
    // Only the Go module tag and the PATCH see the token.
    assert.match(promote, /GH_TOKEN="\$patch_token" gh api --method PATCH/);
    assert.equal([...publish.matchAll(/--method PATCH/g)].length, 1);
    assert.equal([...publish.matchAll(/release_patch --/g)].length, 2);
    assert.equal([...promote.matchAll(/GH_TOKEN="\$patch_token"/g)].length, 2);
});

test("workflow version checks use the parsers' canonical pattern", () => {
    const workflow = readFileSync(new URL("../.github/workflows/release.yml", import.meta.url), "utf8");
    const canonical = String.raw`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`;
    const checks = [...workflow.matchAll(/=~ (\^v\S+) \]\]/g)].map(([, pattern]) => pattern);
    assert.equal(checks.length, 3);
    for (const pattern of checks) assert.equal(pattern, canonical);
    const pattern = new RegExp(canonical);
    for (const version of ["v0.13.6", "v1.0.0", "v0.0.0", "v10.20.30"]) assert.ok(pattern.test(version), version);
    for (const version of ["v0.13.09", "v00.13.6", "v0.013.6", "0.13.6", "v0.13", "v0.13.6-rc.1"]) {
        assert.equal(pattern.test(version), false, version);
    }
});

test("a tag push for frozen qualified assets never rebuilds them, even on an unreadable listing", () => {
    const workflow = readFileSync(new URL("../.github/workflows/release.yml", import.meta.url), "utf8");
    const frozen = workflowJob(workflow, "frozen-qualification");
    assert.match(frozen, /\|\| found=\$\?/);
    assert.match(frozen, /\*\) echo "::error::could not read the release listing[^\n]*exit 1 ;;/);
    assert.doesNotMatch(frozen, /if jq -es/);
    for (const job of ["release", "sdk"]) {
        assert.match(workflow, new RegExp(`\\n  ${job}:\\n    needs: frozen-qualification\\n    if: needs\\.frozen-qualification\\.outputs\\.frozen != 'true' && `));
    }
});

test("workflow parity compares a source's workflows with master and fails closed", () => {
    const script = fileURLToPath(new URL("release_workflow_parity.sh", import.meta.url));
    const directory = mkdtempSync(join(tmpdir(), "micropod-parity-test-"));
    const git = (...args) => {
        const result = spawnSync("git", ["-c", "user.name=t", "-c", "user.email=t@example.org", ...args], { cwd: directory, encoding: "utf8" });
        assert.equal(result.status, 0, result.stderr);
        return result.stdout.trim();
    };
    const parity = (...args) => spawnSync("bash", [script, ...args], { cwd: directory, encoding: "utf8" });
    try {
        git("init", "-q", "-b", "master");
        mkdirSync(join(directory, ".github/workflows"), { recursive: true });
        writeFileSync(join(directory, ".github/workflows/release.yml"), "name: Release\n");
        writeFileSync(join(directory, "README"), "one\n");
        git("add", "-A"); git("commit", "-qm", "source");
        const source = git("rev-parse", "HEAD");
        writeFileSync(join(directory, "README"), "two\n");
        git("commit", "-qam", "docs only");
        assert.equal(parity(source, "master").status, 0);
        writeFileSync(join(directory, ".github/workflows/release.yml"), "name: Release\non: push\n");
        git("commit", "-qam", "workflow change");
        const changed = parity(source, "master");
        assert.equal(changed.status, 1);
        assert.equal(changed.stdout.trim(), ".github/workflows/release.yml");
        for (const args of [["master", "master"], ["0".repeat(40), "master"], [source, "missing-branch"], []]) {
            assert.equal(parity(...args).status, 2, JSON.stringify(args));
        }
    } finally { rmSync(directory, { recursive: true }); }
});

test("stable workload publication requires untampered manual and automatic physical results", () => {
    const directory = mkdtempSync(join(tmpdir(), "micropod-continuity-test-"));
    try {
        const id = "test-operation";
        const snapshot = (name) => Buffer.from(JSON.stringify({ id: name, createdAt: "2026-11-16T00:00:00Z", image: "alpine", state: "running", mounts: [{ source: name + "-data" }] })).toString("base64");
        const hop = (automatic) => ({ id, automatic, passed: true, update: { schema: 1, phase: "succeeded", targetVersion: "0.13.8", targetSourceRevision: manifest.source }, workloads: [0, 7].map(code => ({ id: `job-${code}`, expectedExit: code, exit: code, artifact: id, logBefore: true, logAfter: true, streamCompleted: true, runtimeIdentityBefore: "boot-process-identity", runtimeIdentityAfter: "boot-process-identity", before: snapshot(`job-${code}`), after: snapshot(`job-${code}`) })) });
        const proof = { schema: 1, source: manifest.source, targetVersion: "0.13.8", faultTestsPassed: true, manual: hop(false), automatic: hop(true) };
        const path = "docs/updater-acceptance/v0.13.8.json";
        mkdirSync(join(directory, "docs/updater-acceptance"), { recursive: true });
        const stable = { ...manifest, tag: "v0.13.8", policy: "workload-preserving-v1", workloadProtocol: 1, minimumUpdaterVersion: "0.13.6", continuityAcceptance: { path, sha256: "" } };
        const save = (value) => {
            const bytes = Buffer.from(JSON.stringify(value));
            writeFileSync(join(directory, path), bytes);
            stable.continuityAcceptance.sha256 = createHash("sha256").update(bytes).digest("hex");
        };
        save(proof);
        assert.equal(publicationOptions(stable, "stable", directory).source, manifest.source);
        for (const mutate of [
            p => { p.manual.passed = false; },
            p => { p.automatic.automatic = false; },
            p => { p.automatic.update.targetSourceRevision = "wrong"; },
            p => { p.automatic.workloads[1].exit = 0; },
            p => { p.automatic.workloads[0].streamCompleted = false; },
            p => { p.manual.workloads[0].runtimeIdentityAfter = "rebooted"; },
            p => { p.manual.workloads[0].after = snapshot("replacement"); },
            p => { p.faultTestsPassed = false; },
            p => { p.automatic.error = "unknown exit"; }
        ]) {
            const changed = structuredClone(proof); mutate(changed); save(changed);
            assert.throws(() => publicationOptions(stable, "stable", directory));
        }
        save(proof);
        writeFileSync(join(directory, path), JSON.stringify({ ...proof, source: "tampered" }));
        assert.throws(() => publicationOptions(stable, "stable", directory), /bytes changed/);
        assert.throws(() => publicationOptions({ ...stable, continuityAcceptance: { path: "../evidence.json", sha256: "a".repeat(64) } }, "stable", directory), /evidence/);
    } finally { rmSync(directory, { recursive: true }); }
});

test("hvf-v1 qualification policy publishes to stable without legacy Apple continuity", () => {
    const directory = mkdtempSync(join(tmpdir(), "micropod-hvf-qual-test-"));
    try {
        const path = "docs/hvf-qualification/v0.14.0.json";
        mkdirSync(join(directory, "docs/hvf-qualification"), { recursive: true });
        const proof = {
            schema: 1, source: manifest.source, targetVersion: "0.14.0",
            payloadVerified: true, smokePassed: true, upgradePassed: true, rollbackPassed: true,
        };
        const record = {
            ...manifest, tag: "v0.14.0", policy: "hvf-v1", workloadProtocol: 1,
            minimumUpdaterVersion: "0.13.6", hvfQualification: { path, sha256: "" },
        };
        const save = (value) => {
            const bytes = Buffer.from(JSON.stringify(value));
            writeFileSync(join(directory, path), bytes);
            record.hvfQualification.sha256 = createHash("sha256").update(bytes).digest("hex");
        };
        save(proof);
        const published = { ...release(), tag_name: "v0.14.0" };
        validateMetadata(published, record);
        const opts = publicationOptions(record, "stable", directory);
        assert.equal(opts.version, "v0.14.0");
        assert.equal(opts.source, manifest.source);
        // Missing or failed HVF qualification fields are refused.
        for (const field of ["payloadVerified", "smokePassed", "upgradePassed", "rollbackPassed"]) {
            const bad = structuredClone(proof);
            bad[field] = false;
            save(bad);
            assert.throws(() => publicationOptions(record, "stable", directory), /incomplete HVF qualification/);
        }
        save(proof);
        writeFileSync(join(directory, path), JSON.stringify({ ...proof, source: "tampered" }));
        assert.throws(() => publicationOptions(record, "stable", directory), /HVF qualification bytes changed/);
        assert.throws(() => publicationOptions({ ...record, hvfQualification: null }, "stable", directory), /missing HVF qualification/);
    } finally { rmSync(directory, { recursive: true }); }
});
