#!/usr/bin/env node
// Which of ci.yml's jobs a push or pull request needs (ci.yml's `changes` job).
//
// A job is skipped only on evidence: the nearest first-parent ancestor whose
// ci.yml push run on master succeeded (the base) differs from this commit in
// none of the job's inputs, so the job's inputs are exactly those of a tree
// on which it already passed. (Each green run was itself either run or
// skipped on the same evidence, so by induction every skip rests on a pass.)
// Everything runs, failing closed, when there is no such base, when the diff
// or the run lookup fails, for any other event, or when a file that decides
// what runs (.github/, this script, the record check) changed.
//
// A commit that changes only reviewed release records
// (docs/qualified-releases/vX.Y.Z.json, added or modified) runs no test job:
// the release-record job checks each record instead (scripts/ci_record_check.mjs).
//
//   node scripts/ci_changes.mjs            (in Actions: writes $GITHUB_OUTPUT)
//   node scripts/ci_changes.mjs --explain  (locally: prints the decision for HEAD)
import { execFileSync } from "node:child_process";
import { appendFileSync } from "node:fs";
import { pathToFileURL } from "node:url";

// Changes here run everything: they decide what runs.
export const CONTROL = [".github/", "scripts/ci_changes.mjs", "scripts/ci_record_check.mjs"];

// Paths no Swift build or test reads, except the SWIFT_READS beneath them.
// scripts/ci_changes.test.mjs fails if Sources/, Tests/ or Package.swift
// name a file under these that SWIFT_READS does not cover.
export const SWIFT_UNREAD = ["docs/", "landing/", "blog/", "web/", "vmm/", "guest/", "README.md"];
export const SWIFT_READS = ["docs/contracts/", "guest/runner/testdata/"];

// Inputs of the jobs that run only when theirs change. Anything not listed
// for a job is not read by it (checked for guest-go's Go tests in
// scripts/ci_changes.test.mjs).
export const JOB_INPUTS = {
    vmm: ["vmm/"],
    guest: ["guest/", "vmm/guest-init/", "ci/runner/", ".go-version"],
    sdk: ["proto/", "sdk/", "api/", "Sources/MicropodCore/Generated/", "buf.yaml", "buf.lock", "buf.gen.yaml",
        "buf.gen.sdk.yaml", "scripts/gen-sdk.sh", ".go-version"],
};

export const RECORD = /^docs\/qualified-releases\/v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.json$/;
export const OUTPUTS = ["swift", "vmm", "guest", "sdk", "lint", "other"];

export const within = (path, prefixes) => prefixes.some((p) => (p.endsWith("/") ? path.startsWith(p) : path === p));

// `git diff --name-status -z --no-renames` output: status NUL path NUL ...
export function parseNameStatus(text) {
    const fields = text.split("\0");
    if (fields.at(-1) === "") fields.pop();
    if (fields.length % 2 !== 0) throw new Error("unexpected git diff --name-status output");
    const changes = [];
    for (let i = 0; i < fields.length; i += 2) changes.push({ status: fields[i], path: fields[i + 1] });
    return changes;
}

function all(value, extra) {
    return { ...Object.fromEntries(OUTPUTS.map((name) => [name, value])), ...extra };
}

// The decision for a list of {status, path} changes from a green base.
export function classify(changes) {
    const paths = changes.map((c) => c.path);
    const records = changes.filter((c) => RECORD.test(c.path) && (c.status === "A" || c.status === "M")).map((c) => c.path);
    const control = paths.filter((p) => within(p, CONTROL));
    if (control.length) {
        return all(true, { records, recordOnly: false, recordCheck: true, reason: `changes what runs: ${control.join(", ")}` });
    }
    if (changes.length && records.length === changes.length) {
        return all(false, { records, recordOnly: true, recordCheck: true, reason: "only reviewed release records changed" });
    }
    const decision = {
        swift: paths.some((p) => !within(p, SWIFT_UNREAD) || within(p, SWIFT_READS)),
        vmm: paths.some((p) => within(p, JOB_INPUTS.vmm)),
        guest: paths.some((p) => within(p, JOB_INPUTS.guest)),
        sdk: paths.some((p) => within(p, JOB_INPUTS.sdk)),
        lint: changes.length > 0,
        other: changes.length > 0,
    };
    return { ...decision, records, recordOnly: false, recordCheck: records.length > 0,
        reason: changes.length ? `${changes.length} changed file(s)` : "no file changed" };
}

export function everything(reason) {
    return all(true, { records: [], recordOnly: false, recordCheck: false, full: true, reason });
}

// The nearest ancestor (first-parent order) with a successful ci.yml push run.
export function chooseBase(ancestors, green) {
    return ancestors.find((sha) => green.has(sha)) ?? null;
}

// io: { git(args) -> stdout, greenShas() -> Set, event }
export function decide(io) {
    if (io.event !== "push" && io.event !== "pull_request") return everything(`event ${io.event} always runs everything`);
    let ancestors;
    try {
        const parents = io.git(["rev-list", "--parents", "-n", "1", "HEAD"]).trim().split(/\s+/);
        if (parents.length < 2) return everything("HEAD has no parent to compare with");
        // A pull request's HEAD is its merge commit: the first parent is the base branch.
        ancestors = io.git(["rev-list", "--first-parent", "--max-count=200", "HEAD^1"]).trim().split("\n").filter(Boolean);
    } catch (error) {
        return everything(`history unavailable: ${error.message.split("\n")[0]}`);
    }
    let green;
    try {
        green = io.greenShas();
    } catch (error) {
        return everything(`could not list successful ci.yml runs: ${error.message.split("\n")[0]}`);
    }
    const base = chooseBase(ancestors, green);
    if (!base) return everything(`no ancestor within ${ancestors.length} commits has a successful ci.yml push run`);
    let changes;
    try {
        changes = parseNameStatus(io.git(["diff", "--name-status", "-z", "--no-renames", base, "HEAD"]));
    } catch (error) {
        return everything(`could not diff against ${base}: ${error.message.split("\n")[0]}`);
    }
    return { ...classify(changes), full: false, base, changed: changes.length };
}

function githubIO() {
    const repo = process.env.GITHUB_REPOSITORY || "castlemilk/micropod";
    return {
        event: process.env.GITHUB_EVENT_NAME,
        git: (args) => execFileSync("git", args, { encoding: "utf8", maxBuffer: 64 << 20, stdio: ["ignore", "pipe", "pipe"] }),
        greenShas: () => {
            const out = execFileSync("gh", ["api", "-X", "GET", `repos/${repo}/actions/workflows/ci.yml/runs`,
                "-f", "branch=master", "-f", "event=push", "-f", "status=success", "-f", "per_page=100",
                "--jq", ".workflow_runs[] | select(.conclusion == \"success\") | .head_sha"],
            { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
            return new Set(out.split("\n").filter(Boolean));
        },
    };
}

function report(decision) {
    const lines = [
        `ci.yml change set: ${decision.reason}`,
        decision.base ? `  base (ci.yml passed there): ${decision.base}` : "  base: none, so everything runs",
        ...OUTPUTS.map((name) => `  ${name}: ${decision[name] ? "run" : "skip"}`),
        `  record check: ${decision.recordCheck ? (decision.records.length ? decision.records.join(" ") : "newest record") : "none"}`,
    ];
    return lines.join("\n");
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
    const io = githubIO();
    if (process.argv.includes("--explain") && !io.event) io.event = "push";
    let decision;
    try {
        decision = decide(io);
    } catch (error) {
        decision = everything(`unexpected error: ${error.message}`);
    }
    console.log(report(decision));
    if (process.env.GITHUB_OUTPUT) {
        const out = OUTPUTS.map((name) => `${name}=${decision[name]}`);
        out.push(`record_only=${decision.recordOnly}`, `record_check=${decision.recordCheck}`,
            `records=${decision.records.join(" ")}`, `base=${decision.base ?? ""}`, `reason=${decision.reason.replace(/\n/g, " ")}`);
        appendFileSync(process.env.GITHUB_OUTPUT, out.join("\n") + "\n");
    }
    if (process.env.GITHUB_STEP_SUMMARY) appendFileSync(process.env.GITHUB_STEP_SUMMARY, "```\n" + report(decision) + "\n```\n");
}
