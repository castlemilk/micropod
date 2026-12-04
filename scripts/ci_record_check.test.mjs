// Tests for the offline parts of scripts/ci_record_check.mjs (ci.yml's
// release-record job). The GitHub checks run against the real repository in
// that job; here: record shape, channel, the newest record, and that the
// feed item renders (or is refused) as publication would.
//
//   node --test scripts/ci_record_check.test.mjs
import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { channelFor, checkFeed, checkShape, feedFor, newestRecord } from "./ci_record_check.mjs";

const ROOT = fileURLToPath(new URL("..", import.meta.url));
const sha = (c) => c.repeat(64);
const record = (over = {}) => ({
    policy: "workload-preserving-candidate", tag: "v0.14.5", source: "a".repeat(40), releaseID: 468556057,
    qualificationRun: 47239381670, workloadProtocol: 1, minimumUpdaterVersion: "0.13.6",
    sparkleSignature: Buffer.alloc(64, 1).toString("base64"),
    assets: {
        "Micropod.dmg": { id: 1, size: 10, sha256: sha("b") },
        "qualification-source.txt": { id: 2, size: 41, sha256: sha("c") },
    },
    runtimeComponentsSecurityFloor: null,
    ...over,
});

test("a candidate goes to the qualification feed, everything else to stable", () => {
    assert.equal(channelFor("workload-preserving-candidate"), "qualification");
    for (const policy of ["informational", "workload-preserving-v1", "hvf-v1"]) assert.equal(channelFor(policy), "stable");
    assert.equal(feedFor("qualification"), "landing/qualification-appcast.xml");
    assert.equal(feedFor("stable"), "landing/appcast.xml");
});

test("a well-formed record passes the shape check", () => {
    assert.equal(checkShape("docs/qualified-releases/v0.14.5.json", record()), "qualification");
});

test("malformed records are refused", () => {
    const path = "docs/qualified-releases/v0.14.5.json";
    const cases = {
        "tag does not match": [path, record({ tag: "v0.14.6" })],
        "bad file name": ["docs/qualified-releases/v0.14.5-rc.json", record()],
        "unknown policy": [path, record({ policy: "yolo" })],
        "short source": [path, record({ source: "abc123" })],
        "missing run": [path, record({ qualificationRun: undefined })],
        "string release id": [path, record({ releaseID: "468556057" })],
        "no assets": [path, record({ assets: {} })],
        "unpinned asset": [path, record({ assets: { ...record().assets, "Micropod.dmg": { id: 1, size: 10 } } })],
        "no qualification source": [path, record({ assets: { "Micropod.dmg": record().assets["Micropod.dmg"] } })],
    };
    for (const [name, [p, r]] of Object.entries(cases)) assert.throws(() => checkShape(p, r), undefined, name);
});

test("the newest record is the highest version, not the last name", () => {
    const dir = mkdtempSync(join(tmpdir(), "records-"));
    try {
        for (const name of ["v0.9.0.json", "v0.14.5.json", "v0.14.10.json", "notes.md"]) writeFileSync(join(dir, name), "{}");
        assert.equal(newestRecord(dir), `${dir}/v0.14.10.json`);
    } finally { rmSync(dir, { recursive: true, force: true }); }
});

test("the feed item renders for its channel and is refused for the wrong one", () => {
    assert.match(checkFeed(record(), "qualification", ROOT), /0\.14\.5/);
    assert.throws(() => checkFeed(record(), "stable", ROOT), /candidate cannot enter the stable feed/);
    assert.throws(() => checkFeed(record({ policy: "hvf-v1" }), "stable", ROOT), /missing HVF qualification evidence/);
});
