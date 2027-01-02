// Tests for scripts/ci_changes.mjs: which ci.yml jobs a change set runs, the
// evidence a skip needs, and guards that keep the job input lists honest
// against what the Swift, Go and Rust code actually reads.
//
//   node --test scripts/ci_changes.test.mjs
import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { readdirSync, readFileSync, statSync } from "node:fs";
import { builtinModules } from "node:module";
import { dirname, isAbsolute, join, normalize, relative, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import {
    CONTROL, JOB_INPUTS, MACOS_TESTS, OUTPUTS, SHELL_CHECKED, SWIFT_READS, SWIFT_UNREAD, chooseBase, classify, decide,
    environmentOfThisRunner, githubIO, parseNameStatus, runsOn, within,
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
        "sdk/go/client.go": ["sdk", "lint"],
        "sdk/ts/src/index.ts": ["sdk", "lint"],
        "bench/run.sh": ["lint"],
        "Casks/micropod.rb": ["lint"],
        "AGENTS.md": ["lint"],
        "CLAUDE.md": ["lint"],
        "Package.resolved": ["swift", "lint", "macos"],
        "scripts/package_app.sh": ["swift", "lint", "macos"],
        "scripts/verify_release_payload.sh": ["swift", "lint", "macos"],
        "signing/micropod-vmm.entitlements": ["swift", "lint", "macos"],
        "scripts/release_lib.test.mjs": ["swift", "lint", "macos"],
        ".githooks/pre-push": ["swift", "lint", "macos"],
        "scripts/fixtures/caches/qprobe.sh": ["swift", "lint", "macos"],
        "scripts/ci_rig_go.sh": ["swift", "guest", "dockercli", "lint", "macos"],
        "scripts/some_new_script.sh": ["swift", "lint", "macos"],
        "ci/worker-pipeline.sh": ["swift", "lint", "macos"],
        "scripts/release_publication.test.mjs": ["swift", "lint"],
        "scripts/bench_package_caches.py": ["swift", "lint", "other"],
        ".nvmrc": ["swift", "sdk", "lint", "macos", "other"],
        ".go-version": ["swift", "guest", "dockercli", "sdk", "lint", "other"],
        "dockercli/internal/cli/cli.go": ["dockercli", "lint"],
        "dockercli/conformance/testdata/grammar.json": ["dockercli", "lint"],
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
const JOB_NAMES = ["build-test (part 1)", "build-test (part 2)", "lint", "generated-sdk", "vmm-rust", "guest-go", "docker-cli",
    "macos-scripts", "cache-eval-fast"];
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
        currentEnvironment: (label, ofGroup) => current(label, ofGroup),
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

test("GitHub is asked each question once, however many outputs need its answer", () => {
    const calls = [];
    const call = (args) => {
        calls.push(args.slice(0, 3).join(" "));
        if (args.some((a) => a.includes("/annotations"))) return "rig-image\n";
        if (args.some((a) => a.includes("/jobs"))) return JSON.stringify([{ id: 7, name: "build-test (part 1)",
            conclusion: "success", status: "completed", labels: ["micropod-ci-swift"], startedAt: "2026-12-08T00:00:00Z" }]);
        return JSON.stringify([101, 102]);
    };
    const io = githubIO(call);
    for (let i = 0; i < 3; i++) {
        io.jobs(101);
        io.environment(7);
        io.currentEnvironment("micropod-ci-swift");
    }
    assert.deepEqual([...new Set(calls)].length, calls.length, `repeated: ${calls.join("; ")}`);
});

test("currentEnvironment walks completed runs lazily and past 6 skipped runs", () => {
    const jobCalls = [];
    const call = (args) => {
        const endpoint = args.find((a) => a.startsWith("repos/")) || "";
        if (endpoint.includes("/workflows/ci.yml/runs")) {
            assert.ok(args.includes("per_page=30"), args.join(" "));
            assert.ok(args.includes("status=completed"), args.join(" "));
            return JSON.stringify([210, 209, 208, 207, 206, 205, 204, 203]);
        }
        if (endpoint.includes("/jobs")) {
            const id = Number(endpoint.match(/runs\/(\d+)\/jobs/)[1]);
            jobCalls.push(id);
            if (id === 210) {
                return JSON.stringify([
                    { id: 1001, name: "docker-cli", conclusion: "success", status: "completed", labels: ["micropod-ci"], startedAt: "2026-12-12T10:00:00Z" },
                    { id: 1002, name: "vmm-rust", conclusion: "skipped", status: "completed", labels: ["micropod-ci"], startedAt: "2026-12-12T10:00:00Z" },
                ]);
            }
            if (id === 203) {
                return JSON.stringify([
                    { id: 2001, name: "vmm-rust", conclusion: "success", status: "completed", labels: ["micropod-ci"], startedAt: "2026-12-10T10:00:00Z" },
                ]);
            }
            return JSON.stringify([
                { id: 3000 + id, name: "vmm-rust", conclusion: "skipped", status: "completed", labels: ["micropod-ci"], startedAt: "2026-12-11T10:00:00Z" },
            ]);
        }
        if (endpoint.includes("/check-runs/1001/annotations")) return "rig-macos25F80-xcode17F42\n";
        if (endpoint.includes("/check-runs/2001/annotations")) return "rig-macos25F80-xcode17F42-rustc1.99.1-cargo1.99.1\n";
        return "";
    };
    const fake = githubIO(call);
    assert.equal(fake.currentEnvironment("micropod-ci", (name) => name !== "vmm-rust"), "rig-macos25F80-xcode17F42");
    assert.deepEqual(jobCalls, [210], "stops on the first run with a matching job instead of fetching all runs");
    assert.equal(fake.currentEnvironment("micropod-ci", (name) => name === "vmm-rust"), "rig-macos25F80-xcode17F42-rustc1.99.1-cargo1.99.1");
    assert.deepEqual(jobCalls, [210, 209, 208, 207, 206, 205, 204, 203], "walks past 6 skipped runs to find vmm-rust's image");
});

test("greenRuns accepts successful push and workflow_dispatch runs on master", () => {
    let seenArgs = null;
    const call = (args) => {
        seenArgs = args;
        return JSON.stringify([{ id: 42, sha: "abc", startedAt: daysAgo(0.1) }]);
    };
    const fake = githubIO(call);
    assert.deepEqual(fake.greenRuns(), [{ id: 42, sha: "abc", startedAt: daysAgo(0.1) }]);
    assert.ok(!seenArgs.includes("event=push"), `should not filter out workflow_dispatch: ${seenArgs.join(" ")}`);
    const jq = seenArgs[seenArgs.indexOf("--jq") + 1];
    assert.match(jq, /\.event == "push" or \.event == "workflow_dispatch"/);
    // When the same ancestor commit has both a partial push and a full workflow_dispatch,
    // both runs are inspected for evidence.
    const partialPush = ran(11, { "build-test (part 1)": { conclusion: "skipped" }, "build-test (part 2)": { conclusion: "skipped" } });
    const fullDispatch = ran(12);
    const d = decide(io({
        ancestors: "p0\n",
        green: [{ id: 11, sha: "p0", startedAt: daysAgo(0.5) }, { id: 12, sha: "p0", startedAt: daysAgo(0.4) }],
        jobs: { 11: partialPush, 12: fullDispatch },
    }));
    assert.deepEqual(runs(d), []);
    assert.equal(d.evidence.swift.run, 12);
});

test("currentEnvironments accepts heterogeneous active Cuttlefish rigs and invalidates upgraded builds", () => {
    const annCalls = [];
    const call = (args) => {
        const endpoint = args.find((a) => a.startsWith("repos/")) || "";
        if (endpoint.includes("/workflows/ci.yml/runs")) return JSON.stringify([302, 301, 300]);
        if (endpoint.includes("/runs/302/jobs")) {
            return JSON.stringify([
                { id: 5001, name: "docker-cli", conclusion: "success", status: "completed", labels: ["micropod-ci"], startedAt: "2026-12-12T12:00:00Z", runnerName: "cuttlefish-Gamma-128GB" },
                { id: 5002, name: "macos-scripts", conclusion: "success", status: "completed", labels: ["micropod-ci"], startedAt: "2026-12-12T11:59:00Z", runnerName: "cuttlefish-Gamma-64GB" },
            ]);
        }
        if (endpoint.includes("/runs/301/jobs")) {
            return JSON.stringify([
                // Same runner with an older Xcode build — must not be re-queried or allowed.
                { id: 5003, name: "docker-cli", conclusion: "success", status: "completed", labels: ["micropod-ci"], startedAt: "2026-12-12T10:00:00Z", runnerName: "cuttlefish-Gamma-128GB" },
            ]);
        }
        if (endpoint.includes("/runs/300/jobs")) {
            return JSON.stringify([
                { id: 5004, name: "docker-cli", conclusion: "success", status: "completed", labels: ["micropod-ci"], startedAt: "2026-12-12T09:00:00Z", runnerName: "cuttlefish-Gamma-64GB" },
            ]);
        }
        if (endpoint.includes("/check-runs/")) {
            const id = Number(endpoint.match(/check-runs\/(\d+)\/annotations/)[1]);
            annCalls.push(id);
            return ({
                5001: "rig-macos25F80-xcode17F113\n",
                5002: "rig-macos25F84-xcode17F42\n",
                5003: "rig-macos25F80-xcode17F99\n",
                5004: "rig-macos25F84-xcode17F30\n",
            })[id] || "";
        }
        return "";
    };
    const fake = githubIO(call);
    const envs = fake.currentEnvironments("micropod-ci", (name) => name !== "vmm-rust");
    assert.deepEqual(envs.sort(), ["rig-macos25F80-xcode17F113", "rig-macos25F84-xcode17F42"]);
    assert.deepEqual(annCalls, [5001, 5002], "never fetches annotations twice for an already-seen runner");

    // Split build-test parts across the two active rigs still skip cleanly; a retired build runs.
    const toRig = (label, group) => runsOn(label, group, { CI_MACOS_LABEL: "micropod-ci" });
    const splitImages = {
        "10/build-test (part 1)": "rig-macos25F80-xcode17F113",
        "10/build-test (part 2)": "rig-macos25F84-xcode17F42",
        "10/docker-cli": "rig-macos25F84-xcode17F42",
        "10/macos-scripts": "rig-macos25F80-xcode17F113",
        "10/vmm-rust": "rig-macos25F80-xcode17F113-rustc1.99.1",
    };
    const allowed = (label, ofGroup) => {
        if (label !== "micropod-ci") return [imageOf(label)];
        return ofGroup("vmm-rust")
            ? ["rig-macos25F80-xcode17F113-rustc1.99.1"]
            : ["rig-macos25F80-xcode17F113", "rig-macos25F84-xcode17F42"];
    };
    const pooled = decide({ ...io({ images: splitImages }), runsOn: toRig, currentEnvironments: allowed });
    assert.deepEqual(runs(pooled), []);
    const upgraded = decide({
        ...io({ images: { ...splitImages, "10/docker-cli": "rig-macos25F80-xcode17F99" } }),
        runsOn: toRig,
        currentEnvironments: allowed,
    });
    assert.deepEqual(runs(upgraded), ["dockercli"]);
    assert.match(upgraded.evidence.dockercli.why, /xcode17F99.*micropod-ci now gives/);
});

test("a skip needs a run of that job no older than 7 days", () => {
    const d = decide(io({ green: [{ id: 10, sha: "p0", startedAt: daysAgo(7.5) }] }));
    assert.deepEqual(runs(d), OUTPUTS);
    assert.match(d.evidence.swift.why, /no green run in the last 7 days ran it/);
});

test("a skip needs the image the job would get now", () => {
    const newer = (label) => (label === "macos-26" ? "macos26-20261207.0100.1" : imageOf(label));
    const d = decide(io({ current: newer }));
    assert.deepEqual(runs(d).sort(), ["dockercli", "macos", "swift", "vmm"], "every macos-26 job runs");
    assert.match(d.evidence.swift.why, /ran it on macos26-20261130\.0538\.1, and macos-26 now gives macos26-20261207\.0100\.1/);
    assert.equal(d.guest, false);
    assert.equal(d.lint, false, "lint runs on ubuntu-latest");
    // An image nobody can tell, on either side, runs the job.
    assert.equal(decide(io({ current: () => "" })).swift, true);
    assert.equal(decide(io({ images: { "10/build-test (part 2)": "" } })).swift, true);
    // Parts that ran on different images prove neither.
    assert.equal(decide(io({ images: { "10/build-test (part 2)": "macos26-20261123.0526.1" } })).swift, true);
});

test("on the Cuttlefish rigs a skip needs the environment the rig jobs report now", () => {
    const rigEnv = { CI_MACOS_LABEL: "micropod-ci", CI_SWIFT_LABEL: "micropod-ci-swift" };
    assert.equal(runsOn("macos-26", "vmm", rigEnv), "micropod-ci");
    assert.equal(runsOn("macos-26", "swift", rigEnv), "micropod-ci-swift");
    assert.equal(runsOn("macos-26", "swift", { CI_MACOS_LABEL: "micropod-ci" }), "micropod-ci");
    assert.equal(runsOn("macos-26", "swift", {}), "macos-26");
    assert.equal(runsOn("ubuntu-latest", "lint", rigEnv), "ubuntu-latest", "without CI_LINUX_LABEL ubuntu-latest stays");
    assert.equal(runsOn("ubuntu-latest", "lint", { ...rigEnv, CI_LINUX_LABEL: "isolated" }), "isolated");
    assert.equal(runsOn("ubuntu-24.04-arm", "guest", { ...rigEnv, CI_GUEST_LABEL: "micropod-ci" }), "micropod-ci");
    const rig = "rig-macos25F80-xcode17F42";
    const rigJobs = Object.fromEntries(["build-test (part 1)", "build-test (part 2)", "vmm-rust", "docker-cli", "macos-scripts"]
        .map((name) => [`10/${name}`, rig]));
    const toRig = (label, group) => runsOn(label, group, { CI_MACOS_LABEL: "micropod-ci" });
    const asked = [];
    const same = decide({ ...io({ images: rigJobs, current: (label) => {
        asked.push(label);
        return label === "micropod-ci" ? rig : imageOf(label);
    } }), runsOn: toRig });
    assert.deepEqual(runs(same), []);
    assert.ok(asked.includes("micropod-ci") && !asked.includes("macos-26"), asked.join(" "));
    // The newest rig job reported another rig's builds.
    const other = decide({ ...io({ images: rigJobs,
        current: (label) => (label === "micropod-ci" ? "rig-macos25F80-xcode17F51" : imageOf(label)) }), runsOn: toRig });
    assert.deepEqual(runs(other).sort(), ["dockercli", "macos", "swift", "vmm"]);
    assert.match(other.evidence.swift.why, /ran it on rig-macos25F80-xcode17F42, and micropod-ci now gives rig-macos25F80-xcode17F51/);
    // Evidence from a hosted image does not skip a rig job.
    const hosted = decide({ ...io({ current: (label) => (label === "micropod-ci" ? rig : imageOf(label)) }), runsOn: toRig });
    assert.deepEqual(runs(hosted).sort(), ["dockercli", "macos", "swift", "vmm"]);
    // vmm-rust reports the rig's Rust toolchain too: each group's evidence
    // compares with what that group's jobs report now, not the label's other jobs.
    const rust = `${rig}-rustc1.99.1-cargo1.99.1`;
    const withRust = { ...rigJobs, "10/vmm-rust": rust };
    const byGroup = decide({ ...io({ images: withRust, current: (label, ofGroup) => {
        if (label !== "micropod-ci") return imageOf(label);
        return ofGroup("vmm-rust") ? rust : rig;
    } }), runsOn: toRig });
    assert.deepEqual(runs(byGroup), []);
    const newRust = decide({ ...io({ images: withRust, current: (label, ofGroup) => {
        if (label !== "micropod-ci") return imageOf(label);
        return ofGroup("vmm-rust") ? `${rig}-rustc1.97.1-cargo1.97.1` : rig;
    } }), runsOn: toRig });
    assert.deepEqual(runs(newRust), ["vmm"]);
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
    assert.equal(environmentOfThisRunner({ CI_RUNNER_ENV: "cuttlefish-ubuntu24-aarch64", ImageOS: "ubuntu24" }), "cuttlefish-ubuntu24-aarch64");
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
    const escaped = SWIFT_UNREAD.map((p) => (p.endsWith("/") ? `${p.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}[^"\\\\]*` : p.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")));
    const literal = new RegExp(`"(?:\\.\\.\\/)*(${escaped.join("|")})"`, "g");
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

// What a job's tests and scripts read. The scan follows literal paths
// only: a repository path it cannot work out (built from a variable, a
// parameter or an expression) is "computed" and fails the guard, so that
// every file a job reads is named where the scan sees it.

const TRACKED = new Set(execFileSync("git", ["ls-files", "-z"], { cwd: ROOT, encoding: "utf8" }).split("\0").filter(Boolean));
const TRACKED_DIRS = new Set([...TRACKED].flatMap((path) => {
    const parts = path.split("/").slice(0, -1);
    return parts.map((_, i) => parts.slice(0, i + 1).join("/"));
}));

// The repository path of a tracked file, or of a tracked directory with a
// trailing "/", else null (absolute paths, build outputs, other words).
function tracked(path) {
    if (isAbsolute(path)) return null;
    const rel = normalize(path).replace(/\/$/, "");
    if (TRACKED.has(rel)) return rel;
    return TRACKED_DIRS.has(rel) && rel !== "." ? `${rel}/` : null;
}

// Tracked paths named in a string: words with a "/" or tracked root files.
function literalNames(value) {
    return value.split(/[\s"'`=:;|&<>(){},]+/).map((word) => word.replace(/^\.\//, ""))
        .filter((word) => word && !word.startsWith("/") && (word.includes("/") || TRACKED.has(word)))
        .map(tracked).filter(Boolean);
}

const REGEX_AFTER = new Set(["(", ",", "=", ":", "[", "!", "&", "|", "?", "{", "}", ";", "+", "-", "*", "%", "<", ">", "~",
    "^", "=>", "return", "typeof", "case", "do", "else", "in", "of", "new", "delete", "void", "throw", "yield", "await"]);

// JavaScript as tokens: strings, templates (raw), regexes, identifiers, punctuation.
function lexJS(text) {
    const tokens = [];
    const skipString = (j) => {
        const quote = text[j++];
        while (j < text.length && text[j] !== quote) j += text[j] === "\\" ? 2 : 1;
        return j + 1;
    };
    const skipBraces = (j) => {
        for (let depth = 0; j < text.length;) {
            const c = text[j];
            if (c === '"' || c === "'") j = skipString(j);
            else if (c === "`") j = skipTemplate(j);
            else if (c === "}" && --depth === 0) return j + 1;
            else { if (c === "{") depth++; j++; }
        }
        return j;
    };
    const skipTemplate = (j) => {
        for (j++; j < text.length && text[j] !== "`";) {
            if (text[j] === "\\") j += 2;
            else if (text.startsWith("${", j)) j = skipBraces(j + 1);
            else j++;
        }
        return j + 1;
    };
    for (let i = 0; i < text.length;) {
        const c = text[i];
        const start = i;
        const prev = tokens.at(-1);
        if (/\s/.test(c)) i++;
        else if (text.startsWith("//", i)) i = text.includes("\n", i) ? text.indexOf("\n", i) : text.length;
        else if (text.startsWith("/*", i)) i = text.includes("*/", i + 2) ? text.indexOf("*/", i + 2) + 2 : text.length;
        else if (c === '"' || c === "'") {
            i = skipString(i);
            const value = text.slice(start + 1, i - 1).replace(/\\(.)/gs, (_, e) => ({ n: "\n", t: "\t", r: "\r", 0: "\0" })[e] ?? e);
            tokens.push({ type: "str", value });
        } else if (c === "`") {
            i = skipTemplate(i);
            tokens.push({ type: "tmpl", value: text.slice(start + 1, i - 1) });
        } else if (c === "/" && (!prev || (prev.type === "punct" || prev.type === "id") && REGEX_AFTER.has(prev.value))) {
            for (let inClass = false, j = i + 1; j < text.length; j++) {
                if (text[j] === "\\") j++;
                else if (text[j] === "[") inClass = true;
                else if (text[j] === "]") inClass = false;
                else if (text[j] === "/" && !inClass) { i = j + 1; break; }
            }
            while (/[a-z]/i.test(text[i] ?? "")) i++;
            tokens.push({ type: "regex", value: text.slice(start, i) });
        } else if (/[A-Za-z_$]/.test(c)) {
            while (/[\w$]/.test(text[i] ?? "")) i++;
            tokens.push({ type: "id", value: text.slice(start, i) });
        } else if (/[0-9]/.test(c)) {
            while (/[\w.]/.test(text[i] ?? "")) i++;
            tokens.push({ type: "num", value: text.slice(start, i) });
        } else {
            const value = ["=>", "..."].find((p) => text.startsWith(p, i)) ?? c;
            i += value.length;
            tokens.push({ type: "punct", value });
        }
    }
    return tokens;
}

const PATH_CALLS = new Set(["join", "resolve", "dirname", "fileURLToPath", "relative", "normalize"]);
const PATH_WORDS = new Set([...PATH_CALLS, "URL", "new", "pathname", "href", "url", "path", "process", "cwd"]);

// The repository files a JavaScript file names (paths built from
// import.meta.url, process.cwd() or a relative resolve(), relative imports,
// and literal paths in strings), which of them it may run (any but a file
// it only reads as text), and the repository paths it computes.
const READS_TEXT = new Set(["readFileSync", "existsSync", "statSync"]);
const RUNS = new Set(["spawnSync", "spawn", "execFileSync", "execFile", "execSync", "exec"]);
function jsNames(path, text) {
    const tokens = lexJS(text);
    const file = join(ROOT, path);
    const meta = { url: pathToFileURL(file).href, dirname: dirname(file), filename: file };
    const pathModule = { join, dirname, relative, normalize, fileURLToPath, resolve: (...parts) => resolve(ROOT, ...parts) };
    const anchors = new Map();
    const reads = new Set();
    const runs = new Set();
    const computed = [];
    const at = (k) => tokens[k] ?? { type: "end", value: "" };
    const show = (from, to) => tokens.slice(from, to + 1).map((t) => (t.type === "str" ? JSON.stringify(t.value) : t.value)).join(" ");
    const isMeta = (k) => at(k).value === "import" && at(k + 1).value === "." && at(k + 2).value === "meta";
    const isAnchor = (k) => at(k).type === "id" && anchors.has(at(k).value) && at(k - 1).value !== ".";
    const close = (k) => {
        for (let depth = 0, j = k; j < tokens.length; j++) {
            if (tokens[j].type !== "punct") continue;
            if ("([{".includes(tokens[j].value)) depth++;
            else if (")]}".includes(tokens[j].value) && --depth === 0) return j;
        }
        return tokens.length - 1;
    };
    // The last token of a path expression starting at k (a path call,
    // new URL(...) or an anchor, then .pathname and the like), or -1.
    const pathExpression = (k) => {
        let end = -1;
        if (at(k).value === "new" && at(k + 1).value === "URL" && at(k + 2).value === "(") end = close(k + 2);
        else if (at(k).value === "path" && at(k + 1).value === "." && PATH_CALLS.has(at(k + 2).value) && at(k + 3).value === "(") end = close(k + 3);
        else if (PATH_CALLS.has(at(k).value) && at(k).type === "id" && at(k - 1).value !== "." && at(k + 1).value === "(") end = close(k + 1);
        else if (isAnchor(k)) end = k;
        else return -1;
        while (at(end + 1).value === "." && at(end + 2).type === "id" && at(end + 3).value !== "(") end += 2;
        return end;
    };
    const mentionsRepo = (from, to) => {
        for (let j = from; j <= to; j++) if (isMeta(j) || isAnchor(j) || (at(j).value === "process" && at(j + 2).value === "cwd")) return true;
        return false;
    };
    // Its value, if the expression holds only literal strings, anchors and path functions.
    const evaluate = (from, to) => {
        let source = "";
        for (let j = from; j <= to; j++) {
            const t = tokens[j];
            if (t.type === "str" || (t.type === "tmpl" && !t.value.includes("${"))) source += JSON.stringify(t.value);
            else if (isMeta(j)) { source += "META"; j += 2; }
            else if (isAnchor(j)) source += `A[${JSON.stringify(t.value)}]`;
            else if (t.type === "id" && PATH_WORDS.has(t.value)) source += t.value === "new" ? "new " : t.value;
            else if (t.type === "punct" && ["(", ")", ",", "."].includes(t.value)) source += t.value;
            else return undefined;
        }
        try {
            const value = new Function("A", "META", "process", "path", ...Object.keys(pathModule), `return (${source});`)(
                Object.fromEntries(anchors), meta, { cwd: () => ROOT }, pathModule, ...Object.values(pathModule));
            return value instanceof URL ? fileURLToPath(value) : typeof value === "string" ? value : undefined;
        } catch {
            return undefined;
        }
    };
    // Whether tokens from..to are the first argument of readFileSync and the like.
    const readAsText = (from) => at(from - 1).value === "(" && READS_TEXT.has(at(from - 2).value);
    // Whether token k is inside the arguments of a spawn or exec call.
    const calls = [];
    const insideRun = (k) => calls.some(([open, end]) => open < k && k < end);
    tokens.forEach((t, k) => { if (RUNS.has(t.value) && at(k + 1).value === "(") calls.push([k + 1, close(k + 1)]); });
    const note = (value, run) => {
        const name = tracked(relative(ROOT, resolve(ROOT, value)));
        if (name) { reads.add(name); if (run) runs.add(name); }
    };
    const module = (specifier, where) => {
        if (specifier === undefined) computed.push(`${path}: imports a computed module (${where})`);
        else if (specifier.startsWith(".")) note(join(dirname(file), specifier), true);
        else if (!specifier.startsWith("node:") && !builtinModules.includes(specifier)) computed.push(`${path}: imports ${specifier}`);
    };
    for (let k = 0; k < tokens.length; k++) {
        const t = tokens[k];
        // A const or let set to a path: an anchor its later uses resolve against.
        if (["const", "let", "var"].includes(t.value) && at(k + 1).type === "id" && at(k + 2).value === "=") {
            const end = pathExpression(k + 3);
            if (end >= 0 && mentionsRepo(k + 3, end)) {
                const joinedOn = ["+", "-", "?", "|", "&", "[", "`"].includes(at(end + 1).value);
                const value = joinedOn ? undefined : evaluate(k + 3, end);
                if (value === undefined) computed.push(`${path}: ${t.value} ${at(k + 1).value} = ${show(k + 3, end)}`);
                else { anchors.set(at(k + 1).value, value); note(value, false); }
                k = end;
                continue;
            }
        }
        if (t.type === "str" || t.type === "tmpl") {
            for (const name of literalNames(t.type === "str" ? t.value : t.value.replace(/\$\{[^}]*\}/g, " "))) {
                reads.add(name);
                if (insideRun(k)) runs.add(name);
            }
            for (const [, inner] of t.type === "tmpl" ? t.value.matchAll(/\$\{([^}]*)\}/g) : []) {
                const named = inner.match(/[A-Za-z_$][\w$]*/g) ?? [];
                const used = named.find((n) => anchors.has(n));
                const whole = used && inner.trim() === used && TRACKED.has(relative(ROOT, anchors.get(used)));
                if (used && !whole) computed.push(`${path}: \`...\${${inner}}...\``);
                if (whole) note(anchors.get(used), true);
                if (/\bimport\.meta\b|\bprocess\.cwd\b/.test(inner)) computed.push(`${path}: \`...\${${inner}}...\``);
            }
            if (at(k - 1).value === "from" && at(k - 1).type === "id") module(t.value, "from");
            else if (at(k - 1).value === "import" && at(k - 2).value !== ".") module(t.value, "import");
            continue;
        }
        if ((t.value === "import" || t.value === "require") && at(k + 1).value === "(" && at(k - 1).value !== ".") {
            const end = close(k + 1);
            module(end === k + 3 && at(k + 2).type === "str" ? at(k + 2).value : undefined, show(k, end));
            k = end;
            continue;
        }
        const end = pathExpression(k);
        if (end < 0) {
            if (isMeta(k)) computed.push(`${path}: import.meta outside a literal path`);
            continue;
        }
        const plainResolve = t.value === "resolve" && at(k + 1).value === "(";
        if (mentionsRepo(k, end) || plainResolve) {
            const value = evaluate(k, end);
            const fileAnchor = end === k && TRACKED.has(relative(ROOT, anchors.get(t.value)));
            if (value === undefined) computed.push(`${path}: ${show(k, end)}`);
            else if (end === k && !fileAnchor) computed.push(`${path}: ${t.value} used outside a literal path`);
            else note(value, !readAsText(k));
            k = end;
        }
    }
    return { reads: [...reads], runs: [...runs], computed };
}

// The repository files a shell script sources, runs or builds a path to
// from its own location, the ones it sources or runs, and the ones it computes.
function shellNames(path, text) {
    const reads = new Set();
    const runs = new Set();
    const computed = [];
    const at = (rel) => `@REPO@/${normalize(join(dirname(path), rel))}`;
    const here = String.raw`\$\(\s*dirname\s+(?:"\$(?:0|\{0\}|\{BASH_SOURCE(?:\[0\])?\}|BASH_SOURCE)"|\$0)\s*\)`;
    let code = text.split("\n").map((line) => line.replace(/(^|\s)#.*$/, "$1")).join("\n")
        .replace(new RegExp(String.raw`\$\(\s*cd\s+"?${here}(\/[^"\s)&;|]*)?"?\s*&&\s*pwd(?:\s+-P)?\s*\)`, "g"), (_, rest) => at(rest ?? ""))
        .replace(new RegExp(here, "g"), () => at(""));
    const vars = new Map();
    code = code.split("\n").map((raw) => {
        const line = raw.replace(/\$(?:\{([A-Za-z_]\w*)\}|([A-Za-z_]\w*))/g, (m, braced, bare) => vars.get(braced ?? bare) ?? m);
        const set = line.match(/^\s*(?:export\s+|readonly\s+|local\s+)?([A-Za-z_]\w*)=(?:"([^"]*)"|'([^']*)'|([^\s;]*))\s*(?:;|$)/);
        const value = set && (set[2] ?? set[3] ?? set[4]);
        if (value && /^@REPO@\/[^\s$`]*$/.test(value)) { vars.set(set[1], value); return ""; }
        return line;
    }).join("\n");
    const note = (word, why, run) => {
        let w = word.replace(/^["']|["']$/g, "");
        if (/^\$\{?0\}?$/.test(w)) return;
        const inRepo = w.startsWith("@REPO@/");
        if (inRepo) w = w.slice("@REPO@/".length);
        if (/[$`]/.test(w)) {
            // Computed past a directory the repository holds (or its root): it could name any file there.
            const base = normalize(w.slice(0, w.search(/[$`]/)).replace(/[^/]*$/, "") || ".");
            if (inRepo || !isAbsolute(base)) {
                if (base === "." ? inRepo || why : tracked(base)) computed.push(`${path}: ${why || "builds"} ${word.replace("@REPO@", "<repo>")}`);
            }
            return;
        }
        const name = tracked(w);
        if (name) { reads.add(name); if (run) runs.add(name); }
    };
    for (const [word] of code.matchAll(/@REPO@\/[^\s"'`;|&()<>]*/g)) note(word, "", false);
    const running = /(?:^|[\s;&|({`"'])(source|\.|(?:\/bin\/|\/usr\/bin\/env\s+)?(?:ba|z|da)?sh|node|python3?)[ \t]+((?:-[A-Za-z-]+[ \t]+)*)("[^"]*"|'[^']*'|[^\s;&|)<>"']+)/gm;
    for (const [, command, flags, word] of code.matchAll(running)) {
        // -c runs the string (scanned as it stands), -n only parses; an
        // interpreter's argument counts when it is a path or a variable.
        const scriptLike = /^["']?\$\{?\w+\}?["']?$|\/|\.(?:sh|bash|m?js|py)["']?$/.test(word);
        if (!/(^|\s)-[cn]\s/.test(flags) && (command === "source" || command === "." || scriptLike)) note(word, command, true);
    }
    const direct = /(?:^|[;&|({`]|\bthen\b|\bdo\b|\belse\b)[ \t]*((?:\.\/)?(?:scripts|ci|\.githooks)\/[^\s;&|)<>"']+)/gm;
    for (const [, word] of code.matchAll(direct)) note(word, "runs", true);
    return { reads: [...reads], runs: [...runs], computed };
}

const PYTHON_NAMES = String.raw`
import ast, json, sys
tree = ast.parse(sys.stdin.read())
parents = {child: node for node in ast.walk(tree) for child in ast.iter_child_nodes(node)}
out = {"imports": [], "paths": [], "computed": [], "strings": []}

def anchor(node):
    """Where a Path(__file__)... expression points, relative to the file's directory, or None."""
    if isinstance(node, ast.Call) and not node.args and isinstance(node.func, ast.Attribute) \
            and node.func.attr in ("resolve", "absolute"):
        return anchor(node.func.value)
    if isinstance(node, ast.Call) and len(node.args) == 1 and isinstance(node.args[0], ast.Name) \
            and node.args[0].id == "__file__" and getattr(node.func, "id", getattr(node.func, "attr", "")) == "Path":
        return "__FILE__"
    if isinstance(node, ast.Attribute) and node.attr == "parent":
        base = anchor(node.value)
        return base and ("." if base == "__FILE__" else base + "/..")
    if isinstance(node, ast.Subscript) and isinstance(node.value, ast.Attribute) and node.value.attr == "parents" \
            and isinstance(node.slice, ast.Constant) and isinstance(node.slice.value, int):
        base = anchor(node.value.value)
        return base and ("/".join(["."] + [".."] * node.slice.value) if base == "__FILE__" else None)
    if isinstance(node, ast.Name) and node.id in anchors:
        return anchors[node.id]
    return None

def joined(node):
    """(path, computed) for ANCHOR / "a" / "b", or None if node is no such expression."""
    if isinstance(node, ast.BinOp) and isinstance(node.op, ast.Div):
        left = joined(node.left)
        if left is None:
            return None
        if isinstance(node.right, ast.Constant) and isinstance(node.right.value, str):
            return (left[0] + "/" + node.right.value, left[1])
        return (left[0], True)
    base = anchor(node)
    return None if base is None else (base, False)

def up(node):
    """The expression around node, stepping over the attribute of .resolve() and .parents[n]."""
    above = parents.get(node)
    if isinstance(above, ast.Attribute) and above.attr in ("resolve", "absolute", "parents"):
        outer = parents.get(above)
        if isinstance(outer, ast.Call) and outer.func is above or isinstance(outer, ast.Subscript) and outer.value is above:
            return outer
    return above

anchors = {}
for node in tree.body:
    if isinstance(node, ast.Assign) and len(node.targets) == 1 and isinstance(node.targets[0], ast.Name):
        found = joined(node.value)
        if found and not found[1]:
            anchors[node.targets[0].id] = found[0]

for node in ast.walk(tree):
    if isinstance(node, (ast.Import, ast.ImportFrom)):
        if isinstance(node, ast.ImportFrom) and node.level:
            out["computed"].append("a relative import")
            continue
        for name in [alias.name for alias in node.names] if isinstance(node, ast.Import) else [node.module]:
            top = name.split(".")[0]
            if top not in sys.stdlib_module_names:
                out["imports"].append(top)
    elif isinstance(node, ast.Constant) and isinstance(node.value, str):
        out["strings"].append(node.value)
    elif (isinstance(node, ast.Name) and (node.id in anchors or node.id == "__file__")) or isinstance(node, ast.Call) and anchor(node) == "__FILE__":
        top = node
        while (above := up(top)) is not None and joined(above) is not None:
            top = above
        parent = parents.get(top)
        if isinstance(parent, ast.Assign) and isinstance(parent.targets[0], ast.Name) and parent.targets[0].id in anchors:
            continue
        found = joined(top)
        if found is None or found[1]:
            out["computed"].append(ast.unparse(top))
        elif top is node and isinstance(node, ast.Name) and node.id != "__file__":
            # A bare directory anchor may only be git -C's directory.
            grand = parents.get(parent)
            git_dir = isinstance(parent, ast.Call) and getattr(parent.func, "id", "") == "str" \
                and isinstance(grand, (ast.List, ast.Tuple)) and parent in grand.elts and grand.elts.index(parent) > 0 \
                and getattr(grand.elts[grand.elts.index(parent) - 1], "value", None) == "-C"
            if not git_dir:
                out["paths"].append(found[0])
        else:
            out["paths"].append(found[0])
print(json.dumps(out))
`;

// The repository files a Python file imports or names, and the paths it computes.
function pyNames(path, text) {
    const run = spawnSync("python3", ["-I", "-c", PYTHON_NAMES], { input: text, encoding: "utf8" });
    assert.equal(run.status, 0, run.stderr);
    const found = JSON.parse(run.stdout);
    const reads = new Set(found.strings.flatMap(literalNames));
    const computed = found.computed.map((what) => `${path}: ${what}`);
    for (const name of found.imports) {
        const sibling = tracked(join(dirname(path), `${name}.py`));
        if (sibling) reads.add(sibling);
        else computed.push(`${path}: imports ${name}, which is neither the standard library nor a repository module`);
    }
    for (const rel of found.paths) {
        const name = tracked(join(dirname(path), rel));
        if (name) reads.add(name);
        else if (normalize(join(dirname(path), rel)) === ".") computed.push(`${path}: uses the repository root`);
    }
    return { reads: [...reads], runs: [...reads].filter((name) => /\.(?:py|sh)$/.test(name)), computed };
}

const isShell = (path, text) => /\.(?:sh|bash)$/.test(path) || /^#!\S*(?:\/env\s+)?\S*\b(?:ba|z|da)?sh\b/.test(text);

// Every repository file the entries read or run, following what they run
// or import (but the `unfollowed` paths), and every computed path.
function namesOf(entries, unfollowed = []) {
    const reads = new Set(entries);
    const computed = [];
    for (const queue = [...entries], seen = new Set(); queue.length;) {
        const path = queue.shift();
        if (seen.has(path) || path.endsWith("/") || unfollowed.includes(path)) continue;
        seen.add(path);
        const text = readFileSync(join(ROOT, path), "utf8");
        const scan = /\.m?js$/.test(path) ? jsNames : path.endsWith(".py") ? pyNames : isShell(path, text) ? shellNames : null;
        if (!scan) continue;
        const found = scan(path, text);
        computed.push(...found.computed);
        for (const name of found.reads) reads.add(name);
        queue.push(...found.runs);
    }
    return { reads: [...reads].sort(), computed };
}

test("the scan finds what shell sources and runs, and fails on a path it cannot follow", () => {
    const sh = (text) => shellNames("scripts/x.sh", text);
    const lib = { reads: ["scripts/release_lib.sh"], runs: ["scripts/release_lib.sh"], computed: [] };
    assert.deepEqual(sh(". scripts/release_lib.sh\n"), lib);
    assert.deepEqual(sh("set -e; source scripts/release_lib.sh\n"), lib);
    assert.deepEqual(sh('. "$(dirname "$0")/release_lib.sh"\n'), lib);
    assert.deepEqual(sh('ROOT="$(cd "$(dirname "$0")/.." && pwd)"\n. "$ROOT/scripts/release_lib.sh"\n'), lib);
    assert.deepEqual(sh("bash scripts/release_lib.sh --flag\n"), lib);
    assert.deepEqual(sh("if true; then scripts/release_lib.sh; fi\n"), lib);
    assert.deepEqual(sh('HERE=$(dirname "$0")\nexec /bin/bash "$HERE/release_lib.sh"\n'), lib);
    assert.deepEqual(sh('echo "a. b" # . "$LIB"\nsh /q/probe.sh\nbash -c "true"\nbash -n "$file"\n'), { reads: [], runs: [], computed: [] });
    assert.deepEqual(sh('ROOT="$(cd "$(dirname "$0")/.." && pwd)"\ncp "$ROOT/scripts/release_lib.sh" /tmp\n'),
        { reads: ["scripts/release_lib.sh"], runs: [], computed: [] });
    assert.equal(sh('. "$LIB"\n').computed.length, 1);
    assert.equal(sh('source "${LIB}"\n').computed.length, 1);
    assert.equal(sh('bash "$script" x\n').computed.length, 1);
    assert.equal(sh('ROOT="$(cd "$(dirname "$0")/.." && pwd)"\ncat "$ROOT/scripts/$name"\n').computed.length, 1);
    assert.deepEqual(sh('ROOT="$(cd "$(dirname "$0")/.." && pwd)"\nOUT="$ROOT/.build/out/$S"\n'), { reads: [], runs: [], computed: [] });
});

test("the scan finds the files JavaScript names, and fails on a path it cannot follow", () => {
    const js = (text) => jsNames("scripts/x.test.mjs", text);
    const lib = ["scripts/release_lib.sh"];
    const runs = { reads: lib, runs: lib, computed: [] };
    const reads = { reads: lib, runs: [], computed: [] };
    assert.deepEqual(js('const LIB = fileURLToPath(new URL("./release_lib.sh", import.meta.url));\nspawnSync("bash", [LIB]);'), runs);
    assert.deepEqual(js('const LIB = new URL("./release_lib.sh", import.meta.url).pathname;\nrun(`source "${LIB}"`);'), runs);
    assert.deepEqual(js('const repo = join(dirname(fileURLToPath(import.meta.url)), "..");\nconst s = join(repo, "scripts", "release_lib.sh");'), reads);
    assert.deepEqual(js('readFileSync(join(fileURLToPath(new URL("..", import.meta.url)), "scripts/release_lib.sh"));'), reads);
    assert.deepEqual(js("spawnSync('bash', [resolve('scripts/release_lib.sh')]);"), runs);
    assert.deepEqual(js('spawnSync("/bin/bash", ["-c", "source scripts/release_lib.sh"]);'), runs);
    assert.deepEqual(js('import { within } from "./ci_changes.mjs";\nimport { test } from "node:test";'),
        { reads: ["scripts/ci_changes.mjs"], runs: ["scripts/ci_changes.mjs"], computed: [] });
    assert.deepEqual(js('const dir = mkdtempSync(join(tmpdir(), "x"));\njoin(dir, "scripts/nothing.sh");\nx.join("/");'),
        { reads: [], runs: [], computed: [] });
    const fails = (text) => assert.equal(js(text).computed.length, 1, text);
    fails('const repo = join(dirname(fileURLToPath(import.meta.url)), "..");\nconst read = (p) => readFileSync(join(repo, p));');
    fails('const repo = join(dirname(fileURLToPath(import.meta.url)), "..");\nspawnSync("bash", [`${repo}/scripts/x.sh`]);');
    fails('const repo = join(dirname(fileURLToPath(import.meta.url)), "..");\nreadFileSync(repo + "/scripts/x.sh");');
    fails('const s = new URL(name, import.meta.url);');
    fails('const m = await import(`./${name}.mjs`);');
    fails('import yaml from "yaml";');
});

test("the scan finds the modules and files Python names, and fails on a path it cannot follow", () => {
    const py = (text) => pyNames("scripts/x.py", text);
    const bench = ["scripts/bench_package_caches.py"];
    assert.deepEqual(py("import json, os.path\nfrom pathlib import Path\n"), { reads: [], runs: [], computed: [] });
    assert.deepEqual(py("import bench_package_caches\n"), { reads: bench, runs: bench, computed: [] });
    assert.deepEqual(py('ROOT = Path(__file__).resolve().parent.parent\nrun([ROOT / "scripts" / "bench_package_caches.py"])\n'),
        { reads: bench, runs: bench, computed: [] });
    assert.deepEqual(py('ROOT = Path(__file__).resolve().parents[1]\nrun(["git", "-C", str(ROOT), "log"])\n'), { reads: [], runs: [], computed: [] });
    assert.equal(py("import yaml\n").computed.length, 1);
    assert.equal(py("from . import sibling\n").computed.length, 1);
    assert.equal(py('ROOT = Path(__file__).resolve().parent.parent\nopen(ROOT / name)\n').computed.length, 1);
    assert.equal(py('ROOT = Path(__file__).resolve().parent.parent\nfor p in ROOT.glob("*"): pass\n').computed.length, 1);
});

test("macos-scripts' tests read and run no repository file outside its inputs", () => {
    // scripts/ci_inputs.mjs is a CONTROL file whose literals are path-prefix
    // classification rules (SWIFT_UNREAD/SWIFT_READS), not files macos-scripts
    // reads from disk.
    const { reads, computed } = namesOf(MACOS_TESTS, ["scripts/ci_inputs.mjs"]);
    assert.deepEqual(computed, [], "name these files literally, so that the scan sees them");
    for (const name of ["scripts/verify_release_payload.sh", "scripts/release_lib.sh", ".githooks/pre-push", "scripts/fixtures/caches/"]) {
        assert.ok(reads.includes(name), `the scan finds ${name}`);
    }
    const outside = reads.filter((name) => !within(name, JOB_INPUTS.macos) && !SHELL_CHECKED.test(name) && !within(name, CONTROL));
    assert.deepEqual(outside, [], "add these to JOB_INPUTS.macos in scripts/ci_changes.mjs");
});

test("macos-scripts runs MACOS_TESTS and the shell syntax check, under /bin/bash 3.2", () => {
    const workflow = readFileSync(join(ROOT, ".github/workflows/ci.yml"), "utf8");
    const job = workflow.slice(workflow.indexOf("\n  macos-scripts:\n"), workflow.indexOf("\n\n", workflow.indexOf("\n  macos-scripts:\n")));
    assert.deepEqual([...job.matchAll(/scripts\/\S+\.test\.mjs/g)].map(([name]) => name).sort(), [...MACOS_TESTS].sort());
    assert.match(job, /export PATH="\/bin:\$PATH"/);
    assert.match(job, /"\$version" != 3\.2/);
    assert.match(job, /\n\s+bash scripts\/check_shell_syntax\.sh\n/);
    const loop = readFileSync(join(ROOT, "scripts/check_shell_syntax.sh"), "utf8").match(/^for file in (.+); do$/m);
    assert.deepEqual(loop?.[1].split(/\s+/), ["scripts/*.sh", "ci/*.sh"], "SHELL_CHECKED must match check_shell_syntax.sh's globs");
    assert.ok(SHELL_CHECKED.test("scripts/a.sh") && SHELL_CHECKED.test("ci/a.sh") && !SHELL_CHECKED.test("ci/runner/a.sh"));
});

test("every script test that runs a shell script the Macs run is a macos-scripts test", () => {
    // release_workflow_parity.sh runs in release.yml's publish-qualified job, on ubuntu-latest;
    // gen-sdk.sh runs in generated-sdk and release.yml on ubuntu-latest (and check_shell_syntax.sh still checks it under /bin/bash 3.2).
    const linuxOnly = ["scripts/gen-sdk.test.mjs", "scripts/release_publication.test.mjs"];
    const spawnsShell = /\b(?:spawnSync|spawn|execFileSync|execFile|execSync|exec)\(\s*["'`](?:\/bin\/|\/usr\/bin\/env )?(?:ba|z|da)?sh\b/;
    const runsScript = (path, text) => jsNames(path, text).runs.some((name) => isShell(name, readFileSync(join(ROOT, name), "utf8")));
    const shellTests = files("scripts", (path) => path.endsWith(".test.mjs")).filter((path) => {
        if (path === "scripts/ci_changes.test.mjs") return false; // the scan's own examples
        const text = readFileSync(join(ROOT, path), "utf8");
        return spawnsShell.test(text) || runsScript(path, text);
    });
    assert.deepEqual(shellTests.filter((path) => !MACOS_TESTS.includes(path) && !linuxOnly.includes(path)), [],
        "add these to MACOS_TESTS in scripts/ci_changes.mjs (and macos-scripts in ci.yml), or say why the Macs never run their scripts");
});

test("cache-eval-fast's benchmark reads and runs no repository file outside its inputs", () => {
    const workflow = readFileSync(join(ROOT, ".github/workflows/ci.yml"), "utf8");
    assert.match(workflow, /python3 scripts\/bench_ci_cache_eval\.py --layers host /);
    // bench_ci_cache_eval.py names these for its opt-in layers (engine,
    // worker, suite, hvf); cache-eval-fast runs --layers host alone.
    const otherLayers = ["scripts/bench_cache_image/", "scripts/bench_live_kernel.py", "scripts/qualify_ci_worker.py",
        "scripts/run_real_ci_and_cache_suite.py", "scripts/e2e_hvf_caches.sh"];
    const { reads, computed } = namesOf(["scripts/bench_ci_cache_eval.py"], otherLayers);
    assert.deepEqual(computed, [], "name these files literally, so that the scan sees them");
    assert.ok(reads.includes("scripts/bench_package_caches.py"), "the scan finds bench_package_caches.py");
    const outside = reads.filter((name) => !within(name, JOB_INPUTS.other) && !otherLayers.includes(name));
    assert.deepEqual(outside, [], "add these to JOB_INPUTS.other in scripts/ci_changes.mjs");
});

test("the decision files are themselves control files", () => {
    assert.ok(within(".github/workflows/ci.yml", CONTROL));
    assert.ok(within("scripts/ci_changes.mjs", CONTROL));
    assert.ok(within("scripts/ci_record_check.mjs", CONTROL));
});
