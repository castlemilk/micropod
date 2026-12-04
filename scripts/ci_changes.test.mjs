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
    CONTROL, JOB_INPUTS, OUTPUTS, SWIFT_READS, SWIFT_UNREAD, chooseBase, classify, decide, parseNameStatus, within,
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
    assert.deepEqual(runs(d), ["swift", "lint", "other"]);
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
        "guest/runner/main_linux.go": ["guest", "lint", "other"],
        "guest/runner/testdata/sealed_toolchain_refs.json": ["swift", "guest", "lint", "other"],
        "vmm/crates/vmm-virtio/src/virtiofs.rs": ["vmm", "lint", "other"],
        "vmm/guest-init/main.go": ["vmm", "guest", "lint", "other"],
        "ci/runner/start.sh": ["swift", "guest", "lint", "other"],
        "docs/releasing.md": ["lint", "other"],
        "docs/contracts/rig-upgrade-drain.json": ["swift", "lint", "other"],
        "landing/appcast.xml": ["lint", "other"],
        "web/app/page.tsx": ["lint", "other"],
        "README.md": ["lint", "other"],
        "proto/micropod/v1/api.proto": ["swift", "sdk", "lint", "other"],
        "Sources/MicropodCore/Generated/api.pb.swift": ["swift", "sdk", "lint", "other"],
        "sdk/go/client.go": ["swift", "sdk", "lint", "other"],
        "Package.resolved": ["swift", "lint", "other"],
        "scripts/package_app.sh": ["swift", "lint", "other"],
        ".go-version": ["swift", "guest", "sdk", "lint", "other"],
        "Taskfile.yml": ["swift", "lint", "other"],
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

function io({ event = "push", parents = "head p1", ancestors = "p1\np0\n", green = ["p0"], diff = "A\0docs/qualified-releases/v0.14.5.json\0", fail } = {}) {
    return {
        event,
        greenShas: () => { if (fail === "gh") throw new Error("HTTP 502"); return new Set(green); },
        git: (args) => {
            if (fail === args[0]) throw new Error(`git ${args[0]} failed`);
            if (args[0] === "rev-list" && args[1] === "--parents") return parents;
            if (args[0] === "rev-list") return ancestors;
            if (args[0] === "diff") { assert.equal(args.at(-2), green[0]); return diff; }
            throw new Error(`unexpected git ${args.join(" ")}`);
        },
    };
}

test("a record commit on a green base skips the suites", () => {
    const d = decide(io());
    assert.equal(d.full, false);
    assert.equal(d.base, "p0");
    assert.equal(d.recordOnly, true);
    assert.deepEqual(runs(d), []);
});

test("pull requests are decided the same way, from the base branch's history", () => {
    assert.equal(decide(io({ event: "pull_request", parents: "merge base pr" })).recordOnly, true);
});

test("without evidence everything runs", () => {
    const cases = {
        "another event": io({ event: "workflow_dispatch" }),
        "a root commit": io({ parents: "head" }),
        "no green ancestor": io({ green: ["elsewhere"] }),
        "an unreadable history": io({ fail: "rev-list" }),
        "a failed run lookup": io({ fail: "gh" }),
        "a failed diff": io({ fail: "diff" }),
        "an unparsable diff": io({ diff: "M\0" }),
    };
    for (const [name, fake] of Object.entries(cases)) {
        const d = decide(fake);
        assert.equal(d.full, true, name);
        assert.deepEqual(runs(d), OUTPUTS, name);
        assert.equal(d.recordOnly, false, name);
    }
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

test("the decision files are themselves control files", () => {
    assert.ok(within(".github/workflows/ci.yml", CONTROL));
    assert.ok(within("scripts/ci_changes.mjs", CONTROL));
    assert.ok(within("scripts/ci_record_check.mjs", CONTROL));
});
