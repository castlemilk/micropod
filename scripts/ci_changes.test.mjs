// Tests for scripts/ci_changes.mjs: which ci.yml jobs a change set runs, the
// evidence a skip needs, and guards that keep the job input lists honest
// against what the Swift, Go and Rust code actually reads.
//
//   node --test scripts/ci_changes.test.mjs
import { test } from "node:test";
import assert from "node:assert/strict";
import { readdirSync, readFileSync, statSync } from "node:fs";
import { dirname, join, normalize, relative } from "node:path";
import { fileURLToPath } from "node:url";
import {
    CONTROL, JOB_INPUTS, OUTPUTS, SWIFT_READS, SWIFT_UNREAD, chooseBase, classify, decide, environmentOfThisRunner,
    parseNameStatus, within,
} from "./ci_changes.mjs";

const ROOT = fileURLToPath(new URL("..", import.meta.url));
const change = (path, status = "M") => ({ status, path });
const runs = (decision) => OUTPUTS.filter((name) => decision[name]);

test("a release record alone runs no test job, only its check", () => {
    const d = classify([change("docs/qualified-releases/v0.14.5.json", "A")]);
    assert.equal(d.recordOnly, true);
    assert.equal(d.recordCheck, true);
    assert.deepEqual(d.records, ["docs/qualified-releases/v0.14.5.json"]);
    assert.deepEqual(runs(d), []);
});

test("anything beside a record runs what it touches, and the record is still checked", () => {
    const d = classify([change("docs/qualified-releases/v0.14.5.json"), change("Sources/MicropodCore/X.swift")]);
    assert.equal(d.recordOnly, false);
    assert.equal(d.recordCheck, true);
    assert.deepEqual(runs(d), ["swift", "lint"]);
});

test("only added or modified vX.Y.Z.json files count as records", () => {
    for (const c of [
        change("docs/qualified-releases/v0.14.5.json", "D"),
        change("docs/qualified-releases/archive/v0.1.0.json", "A"),
        change("docs/qualified-releases/v0.14.json", "A"),
        change("docs/qualified-releases/v01.14.5.json", "A"),
        change("docs/qualified-releases/README.md", "A"),
    ]) {
        const d = classify([c]);
        assert.equal(d.recordOnly, false, c.path);
        assert.ok(d.lint, `${c.path} still lints`);
    }
});

test("workflow and decision changes run everything", () => {
    for (const path of [".github/workflows/ci.yml", ".github/workflows/release.yml", "scripts/ci_changes.mjs", "scripts/ci_record_check.mjs"]) {
        const d = classify([change(path), change("docs/qualified-releases/v0.14.5.json")]);
        assert.deepEqual(runs(d), OUTPUTS, path);
        assert.equal(d.recordOnly, false);
        assert.equal(d.recordCheck, true, "a changed checker checks the newest record");
    }
});

test("each job runs when its inputs change and only then", () => {
    const cases = {
        "guest/runner/main_linux.go": ["guest", "lint"],
        "guest/runner/testdata/sealed_toolchain_refs.json": ["swift", "guest", "lint"],
        "vmm/crates/vmm-virtio/src/virtiofs.rs": ["vmm", "lint"],
        "vmm/guest-init/main.go": ["vmm", "guest", "lint"],
        "ci/runner/start.sh": ["swift", "guest", "lint"],
        "docs/releasing.md": ["lint"],
        "docs/contracts/rig-upgrade-drain.json": ["swift", "lint"],
        "landing/appcast.xml": ["lint"],
        "web/app/page.tsx": ["lint"],
        "README.md": ["lint"],
        "proto/micropod/v1/api.proto": ["swift", "sdk", "lint"],
        "Sources/MicropodCore/Generated/api.pb.swift": ["swift", "sdk", "lint"],
        "sdk/go/client.go": ["swift", "sdk", "lint"],
        "Package.resolved": ["swift", "lint"],
        "scripts/package_app.sh": ["swift", "lint", "payload"],
        "scripts/verify_release_payload.sh": ["swift", "lint", "payload"],
        "signing/micropod-vmm.entitlements": ["swift", "lint", "payload"],
        "scripts/bench_package_caches.py": ["swift", "lint", "other"],
        ".nvmrc": ["swift", "lint", "other"],
        ".go-version": ["swift", "guest", "sdk", "lint", "other"],
        "Taskfile.yml": ["swift", "lint"],
    };
    for (const [path, expected] of Object.entries(cases)) assert.deepEqual(runs(classify([change(path)])), expected, path);
});

test("an empty change set needs nothing", () => {
    assert.deepEqual(runs(classify([])), []);
});

test("git's -z name-status output parses, including deletions and odd names", () => {
    assert.deepEqual(parseNameStatus("M\0a b.swift\0D\0docs/x\0A\0vmm/é\0"), [
        change("a b.swift"), change("docs/x", "D"), change("vmm/é", "A"),
    ]);
    assert.deepEqual(parseNameStatus(""), []);
    assert.throws(() => parseNameStatus("M\0"));
});

test("the base is the nearest ancestor with a green ci.yml push run", () => {
    assert.equal(chooseBase(["c", "b", "a"], new Set(["a", "b"])), "b");
    assert.equal(chooseBase(["c"], new Set(["a"])), null);
    assert.equal(chooseBase([], new Set(["a"])), null);
});

const NOW = Date.parse("2026-12-04T06:00:00Z");
const daysAgo = (days) => new Date(NOW - days * 864e5).toISOString();
const RECORD_DIFF = "A\0docs/qualified-releases/v0.14.5.json\0";
const JOB_NAMES = ["build-test (part 1)", "build-test (part 2)", "lint", "generated-sdk", "vmm-rust", "guest-go", "release-payload",
    "cache-eval-fast"];
const LABEL = { "guest-go": "ubuntu-24.04-arm", "lint": "ubuntu-latest", "generated-sdk": "ubuntu-latest", "cache-eval-fast": "ubuntu-latest" };
const imageOf = (label) => ({ "macos-26": "macos26-20261130.0538.1", "ubuntu-24.04-arm": "ubuntu24-20261201.1",
    "ubuntu-latest": "ubuntu24-20261201.2" })[label];
// Every job of run `id` passed, each reporting its label's current image.
const ran = (id, over = {}) => JOB_NAMES.map((name) => ({ id: `${id}/${name}`, name, conclusion: "success", ...over[name] }));

function io({ event = "push", full = false, parents = "head p1", ancestors = "p1\np0\n",
    green = [{ id: 10, sha: "p0", startedAt: daysAgo(1) }], diffs = { p0: RECORD_DIFF }, jobs = { 10: ran(10) },
    images = {}, current = imageOf, fail } = {}) {
    const calls = { jobs: 0, environment: 0 };
    return {
        event, full, now: NOW, calls,
        greenRuns: () => { if (fail === "gh") throw new Error("HTTP 502"); return green; },
        jobs: (id) => { calls.jobs++; if (fail === "jobs") throw new Error("HTTP 502"); return jobs[id] ?? []; },
        environment: (jobId) => {
            calls.environment++;
            if (jobId in images) return images[jobId];
            const name = jobId.split("/")[1];
            return imageOf(LABEL[name] ?? "macos-26");
        },
        currentEnvironment: (label) => current(label),
        git: (args) => {
            if (fail === args[0]) throw new Error(`git ${args[0]} failed`);
            if (args[0] === "rev-list" && args[1] === "--parents") return parents;
            if (args[0] === "rev-list") return ancestors;
            if (args[0] === "diff") {
                const from = args.at(-2);
                if (!(from in diffs)) throw new Error(`unexpected diff from ${from}`);
                return diffs[from];
            }
            throw new Error(`unexpected git ${args.join(" ")}`);
        },
    };
}

test("a record commit skips each suite on a recent run of it on today's image", () => {
    const fake = io();
    const d = decide(fake);
    assert.equal(d.full, false);
    assert.equal(d.base, "p0");
    assert.equal(d.recordOnly, true);
    assert.deepEqual(runs(d), []);
    assert.deepEqual(d.evidence.swift, { skip: true, run: 10, sha: "p0", ageDays: 1, image: "macos26-20261130.0538.1" });
    assert.equal(fake.calls.jobs, 1, "one run's jobs serve every output");
});

test("pull requests are decided the same way, from the base branch's history", () => {
    assert.equal(decide(io({ event: "pull_request", parents: "merge base pr" })).recordOnly, true);
});

test("a skip needs a run of that job no older than 7 days", () => {
    const d = decide(io({ green: [{ id: 10, sha: "p0", startedAt: daysAgo(7.5) }] }));
    assert.deepEqual(runs(d), OUTPUTS);
    assert.match(d.evidence.swift.why, /no green run in the last 7 days ran it/);
});

test("a skip needs the image the job would get now", () => {
    const newer = (label) => (label === "macos-26" ? "macos26-20261207.0100.1" : imageOf(label));
    const d = decide(io({ current: newer }));
    assert.deepEqual(runs(d).sort(), ["payload", "swift", "vmm"], "every macos-26 job runs");
    assert.match(d.evidence.swift.why, /ran it on macos26-20261130\.0538\.1, and macos-26 now gives macos26-20261207\.0100\.1/);
    assert.equal(d.guest, false);
    assert.equal(d.lint, false, "lint runs on ubuntu-latest");
    // An image nobody can tell, on either side, runs the job.
    assert.equal(decide(io({ current: () => "" })).swift, true);
    assert.equal(decide(io({ images: { "10/build-test (part 2)": "" } })).swift, true);
    // Parts that ran on different images prove neither.
    assert.equal(decide(io({ images: { "10/build-test (part 2)": "macos26-20261123.0526.1" } })).swift, true);
});

test("a job the base skipped needs the older run that ran it, with its inputs unchanged since", () => {
    const green = [{ id: 11, sha: "p1", startedAt: daysAgo(1) }, { id: 10, sha: "p0", startedAt: daysAgo(2) }];
    const skippedSwift = ran(11, { "build-test (part 1)": { conclusion: "skipped" }, "build-test (part 2)": { conclusion: "skipped" } });
    const base = { event: "push", parents: "head p1", ancestors: "p1\np0\n", green, jobs: { 11: skippedSwift, 10: ran(10) } };
    const docsOnly = decide(io({ ...base, diffs: { p1: RECORD_DIFF, p0: "M\0docs/guide.md\0" } }));
    assert.equal(docsOnly.swift, false);
    assert.equal(docsOnly.evidence.swift.run, 10);
    // Swift changed between the run that ran it and the base that skipped it.
    const swiftBetween = decide(io({ ...base, diffs: { p1: RECORD_DIFF, p0: "M\0Sources/MicropodCore/X.swift\0" } }));
    assert.equal(swiftBetween.swift, true);
    assert.match(swiftBetween.evidence.swift.why, /inputs changed since run 10/);
    assert.equal(swiftBetween.vmm, false, "the base ran vmm-rust itself");
});

test("a failed or missing job is no evidence", () => {
    const failed = ran(10, { "vmm-rust": { conclusion: "failure" } });
    assert.equal(decide(io({ jobs: { 10: failed } })).vmm, true);
    assert.equal(decide(io({ jobs: { 10: ran(10).filter((j) => j.name !== "guest-go") } })).guest, true);
    const lookup = decide(io({ fail: "jobs" }));
    assert.deepEqual(runs(lookup), OUTPUTS);
    assert.match(lookup.evidence.swift.why, /evidence lookup failed/);
});

test("without evidence everything runs", () => {
    const cases = {
        "a full dispatch": io({ event: "workflow_dispatch", full: true }),
        "another event": io({ event: "workflow_dispatch" }),
        "a root commit": io({ parents: "head" }),
        "no green ancestor": io({ green: [{ id: 9, sha: "elsewhere", startedAt: daysAgo(1) }] }),
        "an unreadable history": io({ fail: "rev-list" }),
        "a failed run lookup": io({ fail: "gh" }),
        "a failed diff": io({ fail: "diff" }),
        "an unparsable diff": io({ diffs: { p0: "M\0" } }),
    };
    for (const [name, fake] of Object.entries(cases)) {
        const d = decide(fake);
        assert.equal(d.full, true, name);
        assert.deepEqual(runs(d), OUTPUTS, name);
        assert.equal(d.recordOnly, false, name);
    }
});

test("a runner's environment is its image OS and version", () => {
    assert.equal(environmentOfThisRunner({ ImageOS: "ubuntu24", ImageVersion: "20261201.2" }), "ubuntu24-20261201.2");
    assert.equal(environmentOfThisRunner({}), "");
});

// --- guards: the lists above must match what the code reads -------------

function files(dir, keep) {
    const out = [];
    for (const name of readdirSync(join(ROOT, dir))) {
        const path = join(dir, name);
        if (statSync(join(ROOT, path)).isDirectory()) {
            if (name !== ".build" && name !== "target" && name !== "node_modules") out.push(...files(path, keep));
        } else if (keep(path)) out.push(path);
    }
    return out;
}

test("Swift code names no file under SWIFT_UNREAD except SWIFT_READS", () => {
    const literal = /"(?:\.\.\/)*((?:docs|landing|blog|web|vmm|guest)\/[^"\\]*|README\.md)"/g;
    const unread = [];
    for (const path of [...files("Sources", (p) => p.endsWith(".swift")), ...files("Tests", (p) => p.endsWith(".swift")), "Package.swift"]) {
        for (const [, named] of readFileSync(join(ROOT, path), "utf8").matchAll(literal)) {
            assert.ok(within(named, SWIFT_UNREAD), `${named} should be an unread root`);
            if (!within(named, SWIFT_READS)) unread.push(`${path}: ${named}`);
        }
    }
    assert.deepEqual(unread, [], "add these to SWIFT_READS in scripts/ci_changes.mjs (Swift reads them)");
});

test("guest-go's Go code reads no repository file outside its inputs", () => {
    const read = /os\.(?:ReadFile|Open)\("(\.\.\/[^"]+)"\)/g;
    const outside = [];
    for (const path of [...files("guest", (p) => p.endsWith(".go")), ...files("vmm/guest-init", (p) => p.endsWith(".go"))]) {
        for (const [, rel] of readFileSync(join(ROOT, path), "utf8").matchAll(read)) {
            const target = relative(ROOT, normalize(join(ROOT, dirname(path), rel)));
            if (!within(target, JOB_INPUTS.guest)) outside.push(`${path}: ${target}`);
        }
    }
    assert.deepEqual(outside, [], "add these to JOB_INPUTS.guest in scripts/ci_changes.mjs");
});

test("vmm-rust's crates include no file outside vmm/", () => {
    const include = /include_(?:str|bytes)!\("([^"]+)"\)/g;
    const outside = [];
    for (const path of files("vmm", (p) => p.endsWith(".rs"))) {
        for (const [, rel] of readFileSync(join(ROOT, path), "utf8").matchAll(include)) {
            const target = relative(ROOT, normalize(join(ROOT, dirname(path), rel)));
            if (!within(target, JOB_INPUTS.vmm)) outside.push(`${path}: ${target}`);
        }
    }
    assert.deepEqual(outside, []);
});

test("generated-sdk's inputs cover every buf output directory", () => {
    for (const template of ["buf.gen.yaml", "buf.gen.sdk.yaml"]) {
        assert.ok(within(template, JOB_INPUTS.sdk), template);
        for (const [, out] of readFileSync(join(ROOT, template), "utf8").matchAll(/^\s*out:\s*(\S+)/gm)) {
            assert.ok(within(`${out}/x`, JOB_INPUTS.sdk), `${template} writes ${out}`);
        }
    }
});

test("release-payload's tests read no repository file outside its inputs", () => {
    const named = /(?:join\(repo, |read\()"([^"]+)"\)/g;
    const text = readFileSync(join(ROOT, "scripts/verify_release_payload.test.mjs"), "utf8");
    const paths = [...text.matchAll(named)].map(([, path]) => path);
    assert.ok(paths.includes("scripts/verify_release_payload.sh") && paths.includes("scripts/make_dmg.sh"), "the scan finds the reads");
    const outside = paths.filter((path) => !within(path, JOB_INPUTS.payload) && !within(path, CONTROL));
    assert.deepEqual(outside, [], "add these to JOB_INPUTS.payload in scripts/ci_changes.mjs");
    assert.ok(!/\b(?:source|\.) ["$]/.test(readFileSync(join(ROOT, "scripts/verify_release_payload.sh"), "utf8")),
        "verify_release_payload.sh sources another script: add it to JOB_INPUTS.payload");
});

test("cache-eval-fast's benchmark reads no repository file", () => {
    const text = readFileSync(join(ROOT, "scripts/bench_package_caches.py"), "utf8");
    assert.ok(!/__file__|ROOT\b/.test(text), "bench_package_caches.py reads the repository: add what it reads to JOB_INPUTS.other");
});

test("the decision files are themselves control files", () => {
    assert.ok(within(".github/workflows/ci.yml", CONTROL));
    assert.ok(within("scripts/ci_changes.mjs", CONTROL));
    assert.ok(within("scripts/ci_record_check.mjs", CONTROL));
});
