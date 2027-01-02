#!/usr/bin/env node
// Which of ci.yml's jobs a push or pull request needs (ci.yml's `changes` job).
//
// A job is skipped only on evidence: a successful ci.yml push or
// workflow_dispatch run on master, at a first-parent ancestor, in which that
// job itself ran and passed, at most 7 days old, on an active runner image the
// job would get now, and none of the job's inputs changed since. Then the job's
// inputs are exactly those of a tree on which it passed, on the same image. The
// nearest green ancestor (the base) first decides what this change set touches;
// each skip then needs its own evidence run, which may be further back. The
// image a job would get now is the newest one a ci.yml job on that runner
// label reported (each job posts a ci-environment notice; this job's own
// for ubuntu-latest), so a skip waits until no newer image has been seen.
// The macOS jobs' label is the one ci.yml sent them to in this run
// (runsOn: micropod-ci, or micropod-ci-swift for build-test's parts). On a
// Cuttlefish rig pool the "image" is each active rig's newest macOS and Xcode
// builds (keyed by runner name across recent completed runs), so heterogeneous
// rigs in the same pool do not invalidate each other while any rig's toolchain
// upgrade immediately supersedes its own previous build.
// Everything runs, failing closed, when there is no base, when a lookup or
// diff fails, for any event but push and pull_request (a dispatch, whose
// `full` input says so), or when a file that decides what runs (.github/,
// this script, the record check) changed. A job without evidence runs.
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
import { CONTROL, SWIFT_READS, SWIFT_UNREAD, within } from "./ci_inputs.mjs";

export { CONTROL, SWIFT_READS, SWIFT_UNREAD, within };

// The tests macos-scripts runs under macOS's /bin/bash 3.2: each runs a
// shell script the Macs run. scripts/ci_changes.test.mjs fails if ci.yml
// runs others, or if another test runs bash on a script the Macs run.
export const MACOS_TESTS = ["scripts/check_shell_syntax.test.mjs", "scripts/ci_rig_go.test.mjs", "scripts/e2e_hvf_caches_lib.test.mjs",
    "scripts/pre_push_git_context.test.mjs", "scripts/release_lib.test.mjs", "scripts/rig_cutover_hvf.test.mjs",
    "scripts/stage_hvf_base_disk.test.mjs", "scripts/verify_release_payload.test.mjs"];

// The scripts scripts/check_shell_syntax.sh checks, macos-scripts' other input.
export const SHELL_CHECKED = /^(?:scripts|ci)\/[^/]+\.sh$/;

// Inputs of the jobs that run only when theirs change. Anything not listed
// for a job is not read by it: scripts/ci_changes.test.mjs checks what
// guest-go's Go code, vmm-rust's crates, macos-scripts' tests and the
// scripts they run, and cache-eval-fast's benchmark read.
export const JOB_INPUTS = {
    // On a rig, ci_rig_workspace.sh decides whether vmm/target survives.
    vmm: ["vmm/", "scripts/ci_rig_workspace.sh"],
    guest: ["guest/", "vmm/guest-init/", "ci/runner/", "scripts/ci_rig_go.sh", ".go-version"],
    // Micropod's docker command, a Go module of its own.
    dockercli: ["dockercli/", "scripts/ci_rig_go.sh", ".go-version"],
    sdk: ["proto/", "sdk/", "api/", "Sources/MicropodCore/Generated/", "buf.yaml", "buf.lock", "buf.gen.yaml",
        "buf.gen.sdk.yaml", "scripts/gen-sdk.sh", "Tests/MicropodIntegrationTests/Support/mock-container",
        ".go-version", ".nvmrc"],
    // MACOS_TESTS and every repository file they read or run.
    // release_lib.test.mjs runs release_publish.sh, which runs release_verify.sh, which runs appcast_policy.py.
    macos: [...MACOS_TESTS, ".githooks/pre-push", ".nvmrc", "Package.swift", "Package.resolved",
        "release/updater-policy.json", "scripts/appcast_policy.py", "scripts/check_shell_syntax.sh",
        "scripts/e2e_hvf_caches.sh", "scripts/fixtures/caches/", "scripts/make_dmg.sh", "scripts/package_app.sh",
        "scripts/release_lib.sh", "scripts/release_publish.sh", "scripts/release_verify.sh",
        "scripts/rig_cutover_hvf.sh", "scripts/stage_hvf_base_disk.sh", "scripts/swift_targets.mjs",
        "scripts/verify_release_payload.sh", "signing/"],
    // cache-eval-fast's host layer runs bench_package_caches.py with go and npm.
    other: ["scripts/bench_ci_cache_eval.py", "scripts/bench_package_caches.py", "scripts/ci_benchmark_store.py",
        ".go-version", ".nvmrc"],
};

// The jobs behind each output and the runner label they run on.
// `envMatch` identifies jobs on the same runner label that emit the identical
// ci-environment schema (on a rig, only vmm-rust appends its Rust toolchain).
const nonRustMacJob = (name) => name !== "vmm-rust";
export const GROUPS = {
    swift: { label: "macos-26", job: (name) => /^build-test \(part [0-9]+\)$/.test(name), envMatch: nonRustMacJob },
    lint: { label: "ubuntu-latest", job: (name) => name === "lint" },
    sdk: { label: "ubuntu-latest", job: (name) => name === "generated-sdk" },
    vmm: { label: "macos-26", job: (name) => name === "vmm-rust" },
    guest: { label: "ubuntu-24.04-arm", job: (name) => name === "guest-go" },
    dockercli: { label: "macos-26", job: (name) => name === "docker-cli", envMatch: nonRustMacJob },
    macos: { label: "macos-26", job: (name) => name === "macos-scripts", envMatch: nonRustMacJob },
    other: { label: "ubuntu-latest", job: (name) => name === "cache-eval-fast" },
};
export const MAX_EVIDENCE_AGE_MS = 7 * 24 * 60 * 60 * 1000;
export const MAX_EVIDENCE_RUNS = 30;

export const RECORD = /^docs\/qualified-releases\/v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.json$/;
export const OUTPUTS = ["swift", "vmm", "guest", "dockercli", "sdk", "lint", "macos", "other"];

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
        dockercli: paths.some((p) => within(p, JOB_INPUTS.dockercli)),
        sdk: paths.some((p) => within(p, JOB_INPUTS.sdk)),
        lint: changes.length > 0,
        macos: paths.some((p) => within(p, JOB_INPUTS.macos) || SHELL_CHECKED.test(p)),
        other: paths.some((p) => within(p, JOB_INPUTS.other)),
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

// The evidence for skipping output `name`: the nearest green run, in
// `runs` (nearest first), in which its jobs ran and passed, at most
// MAX_EVIDENCE_AGE_MS old, with none of its inputs changed since and on the
// image the job would get now. Returns { skip: true, run, sha, ageDays,
// image } or { skip: false, why }.
export function evidenceFor(name, runs, io, memo) {
    const group = GROUPS[name];
    for (const run of runs.slice(0, MAX_EVIDENCE_RUNS)) {
        const age = io.now - Date.parse(run.startedAt);
        if (!(age <= MAX_EVIDENCE_AGE_MS)) {
            return { skip: false, why: `no green run in the last 7 days ran it (run ${run.id} is ${(age / 864e5).toFixed(1)} days old)` };
        }
        const jobs = memo(`jobs ${run.id}`, () => io.jobs(run.id)).filter((job) => group.job(job.name));
        if (!jobs.length || !jobs.every((job) => job.conclusion === "success")) continue;
        const since = memo(`diff ${run.sha}`, () => classify(parseNameStatus(
            io.git(["diff", "--name-status", "-z", "--no-renames", run.sha, "HEAD"]))));
        if (since[name]) return { skip: false, why: `its inputs changed since run ${run.id} (${run.sha.slice(0, 9)})` };
        const images = [...new Set(jobs.map((job) => memo(`image ${job.id}`, () => io.environment(job.id)) || ""))];
        const label = io.runsOn ? io.runsOn(group.label, name) : group.label;
        const envMatch = group.envMatch ?? group.job;
        const envKey = `${label} ${name === "vmm" ? "vmm" : group.label === "macos-26" ? "mac" : name}`;
        if (io.currentEnvironments) {
            const allowed = memo(`now-set ${envKey}`, () => io.currentEnvironments(label, envMatch));
            const allowedSet = new Set((allowed || []).filter(Boolean));
            if (!images.length || !allowedSet.size || images.some((image) => !image || !allowedSet.has(image))) {
                const ran = images.map((image) => image || "an unknown image").join(" and ");
                const gives = allowedSet.size ? [...allowedSet].join(" or ") : "an unknown image";
                return { skip: false, why: `run ${run.id} ran it on ${ran}, and ${label} now gives ${gives}` };
            }
            return { skip: true, run: run.id, sha: run.sha, ageDays: Number((age / 864e5).toFixed(2)), image: images.join(" and ") };
        }
        const now = memo(`now ${envKey}`,
            () => io.currentEnvironment(label, envMatch));
        if (images.length !== 1 || !images[0] || !now || images[0] !== now) {
            const ran = images.map((image) => image || "an unknown image").join(" and ");
            return { skip: false, why: `run ${run.id} ran it on ${ran}, and ${label} now gives ${now || "an unknown image"}` };
        }
        return { skip: true, run: run.id, sha: run.sha, ageDays: Number((age / 864e5).toFixed(2)), image: now };
    }
    return { skip: false, why: `none of the nearest ${Math.min(runs.length, MAX_EVIDENCE_RUNS)} green runs ran it` };
}

// io: { event, full, now, git(args) -> stdout, greenRuns() -> [{id, sha, startedAt}] newest first,
//       jobs(runId) -> [{id, name, conclusion}], environment(jobId) -> string,
//       currentEnvironment(label, ofGroup(jobName) -> bool) -> string (of the group's jobs on label),
//       runsOn(label, group) -> label (optional: the label a group's jobs run on in this run) }
export function decide(io) {
    if (io.full) return everything("a full run was requested");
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
        green = new Map();
        for (const run of io.greenRuns()) {
            const list = green.get(run.sha);
            if (list) list.push(run);
            else green.set(run.sha, [run]);
        }
    } catch (error) {
        return everything(`could not list successful ci.yml runs: ${error.message.split("\n")[0]}`);
    }
    const base = chooseBase(ancestors, new Set(green.keys()));
    if (!base) return everything(`no ancestor within ${ancestors.length} commits has a successful ci.yml run`);
    let changes;
    try {
        changes = parseNameStatus(io.git(["diff", "--name-status", "-z", "--no-renames", base, "HEAD"]));
    } catch (error) {
        return everything(`could not diff against ${base}: ${error.message.split("\n")[0]}`);
    }
    const decision = { ...classify(changes), full: false, base, changed: changes.length, evidence: {} };
    const runs = ancestors.flatMap((sha) => green.get(sha) ?? []);
    const cache = new Map();
    const memo = (key, compute) => {
        if (!cache.has(key)) cache.set(key, compute());
        return cache.get(key);
    };
    for (const name of OUTPUTS) {
        if (decision[name]) continue;
        let evidence;
        try {
            evidence = evidenceFor(name, runs, io, memo);
        } catch (error) {
            evidence = { skip: false, why: `evidence lookup failed: ${error.message.split("\n")[0]}` };
        }
        decision.evidence[name] = evidence;
        if (!evidence.skip) decision[name] = true;
    }
    return decision;
}

const gh = (args) => execFileSync("gh", args, { encoding: "utf8", maxBuffer: 64 << 20, stdio: ["ignore", "pipe", "pipe"] });

// once(f) answers each argument once: every output's evidence asks for the
// same runs' jobs, job images and recent runs, and each answer is a GitHub
// API call of about a second on this job's critical path (every other job
// waits for it).
export function once(f) {
    const answers = new Map();
    return (arg) => {
        if (!answers.has(arg)) answers.set(arg, f(arg));
        return answers.get(arg);
    };
}

export function githubIO(call = gh) {
    const repo = process.env.GITHUB_REPOSITORY || "castlemilk/micropod";
    const jobs = once((run) => JSON.parse(call(["api", `repos/${repo}/actions/runs/${run}/jobs?per_page=100`,
        "--jq", "[.jobs[] | {id, name, conclusion, status, labels, startedAt: .started_at, runnerName: .runner_name}]"])));
    const environment = once((job) => call(["api", `repos/${repo}/check-runs/${job}/annotations`,
        "--jq", "[.[] | select(.title == \"ci-environment\") | .message][0] // \"\""]).trim());
    const recentRuns = once(() => JSON.parse(call(["api", "-X", "GET", `repos/${repo}/actions/workflows/ci.yml/runs`,
        "-f", "status=completed", "-f", `per_page=${MAX_EVIDENCE_RUNS}`, "--jq", "[.workflow_runs[] | .id]"])));
    const currentEnvironment = (label, ofGroup = () => true) => {
        if (label === "ubuntu-latest" || (process.env.CI_LINUX_LABEL && label === process.env.CI_LINUX_LABEL)) {
            return environmentOfThisRunner();
        }
        const recent = recentRuns().filter((id) => String(id) !== process.env.GITHUB_RUN_ID);
        let checked = 0;
        for (const run of recent) {
            const candidates = jobs(run)
                .filter((job) => job.labels?.includes(label) && ofGroup(job.name) && job.status === "completed"
                    && job.conclusion !== "skipped" && job.startedAt)
                .sort((a, b) => b.startedAt.localeCompare(a.startedAt));
            for (const job of candidates) {
                const image = environment(job.id);
                if (image) return image;
                if (++checked >= 6) return "";
            }
        }
        return "";
    };
    // Active environments for a label: for hosted or VM images, the single
    // newest image; for persistent Cuttlefish Mac rigs (`rig-*`), the newest
    // image reported by each distinct active runner across up to 3 recent
    // matching runs so heterogeneous rigs in the same pool do not invalidate
    // each other while any rig's toolchain upgrade supersedes its old build.
    const currentEnvironments = (label, ofGroup = () => true) => {
        if (label === "ubuntu-latest" || (process.env.CI_LINUX_LABEL && label === process.env.CI_LINUX_LABEL)) {
            const image = environmentOfThisRunner();
            return image ? [image] : [];
        }
        const recent = recentRuns().filter((id) => String(id) !== process.env.GITHUB_RUN_ID);
        const byRunner = new Map();
        let checked = 0;
        let matchingRuns = 0;
        for (const run of recent) {
            const candidates = jobs(run)
                .filter((job) => job.labels?.includes(label) && ofGroup(job.name) && job.status === "completed"
                    && job.conclusion !== "skipped" && job.startedAt)
                .sort((a, b) => b.startedAt.localeCompare(a.startedAt));
            if (!candidates.length) continue;
            let foundInRun = false;
            for (const job of candidates) {
                if (job.runnerName && byRunner.has(job.runnerName)) {
                    foundInRun = true;
                    continue;
                }
                const image = environment(job.id);
                checked++;
                if (image) {
                    if (!image.startsWith("rig-") || !job.runnerName) {
                        return byRunner.size ? [...new Set(byRunner.values())] : [image];
                    }
                    byRunner.set(job.runnerName, image);
                    foundInRun = true;
                }
                if (checked >= 6) return [...new Set(byRunner.values())];
            }
            if (foundInRun && ++matchingRuns >= 3) break;
        }
        return [...new Set(byRunner.values())];
    };
    return {
        event: process.env.GITHUB_EVENT_NAME,
        full: process.env.CI_FULL === "true",
        now: Date.now(),
        git: (args) => execFileSync("git", args, { encoding: "utf8", maxBuffer: 64 << 20, stdio: ["ignore", "pipe", "pipe"] }),
        greenRuns: () => JSON.parse(call(["api", "-X", "GET", `repos/${repo}/actions/workflows/ci.yml/runs`,
            "-f", "branch=master", "-f", "status=success", "-f", "per_page=100",
            "--jq", "[.workflow_runs[] | select(.conclusion == \"success\" and (.event == \"push\" or .event == \"workflow_dispatch\")) | {id, sha: .head_sha, startedAt: (.run_started_at // .created_at)}]"])),
        jobs,
        environment,
        runsOn: (label, group) => runsOn(label, group),
        currentEnvironment,
        currentEnvironments,
    };
}

// The label a group's jobs run on in this run: ci.yml's changes job maps each
// group to its Cuttlefish runner label (CI_MACOS_LABEL, CI_SWIFT_LABEL,
// CI_LINUX_LABEL, CI_GUEST_LABEL), so a skip needs evidence from the
// environment it gets there.
export function runsOn(label, group, env = process.env) {
    if (label === "macos-26") {
        return (group === "swift" && env.CI_SWIFT_LABEL) || env.CI_MACOS_LABEL || label;
    }
    if (label === "ubuntu-latest") {
        return env.CI_LINUX_LABEL || label;
    }
    if (label === "ubuntu-24.04-arm") {
        return env.CI_GUEST_LABEL || env.CI_LINUX_ARM_LABEL || label;
    }
    return label;
}

// What ci.yml's jobs post as their ci-environment notice.
export function environmentOfThisRunner(env = process.env) {
    if (env.CI_RUNNER_ENV) return env.CI_RUNNER_ENV;
    return env.ImageOS && env.ImageVersion ? `${env.ImageOS}-${env.ImageVersion}` : "";
}

function report(decision) {
    const lines = [
        `ci.yml change set: ${decision.reason}`,
        decision.base ? `  base (ci.yml passed there): ${decision.base}` : "  base: none, so everything runs",
        ...OUTPUTS.map((name) => {
            const evidence = decision.evidence?.[name];
            if (!decision[name]) {
                return `  ${name}: skip (passed in run ${evidence.run} at ${evidence.sha.slice(0, 9)}, ${evidence.ageDays} days ago, on ${evidence.image})`;
            }
            return `  ${name}: run${evidence ? ` (${evidence.why})` : ""}`;
        }),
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
        out.push(`evidence=${JSON.stringify(decision.evidence ?? {})}`);
        out.push(`record_only=${decision.recordOnly}`, `record_check=${decision.recordCheck}`,
            `records=${decision.records.join(" ")}`, `base=${decision.base ?? ""}`, `reason=${decision.reason.replace(/\n/g, " ")}`);
        appendFileSync(process.env.GITHUB_OUTPUT, out.join("\n") + "\n");
    }
    if (process.env.GITHUB_STEP_SUMMARY) appendFileSync(process.env.GITHUB_STEP_SUMMARY, "```\n" + report(decision) + "\n```\n");
}
