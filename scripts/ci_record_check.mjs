#!/usr/bin/env node
// ci.yml's check of reviewed release records (docs/qualified-releases/vX.Y.Z.json).
// A commit that changes only records runs this instead of the test suites
// (scripts/ci_changes.mjs), so it proves what makes that safe, read-only:
//   - the record is well formed and its policy renders a feed item for its
//     channel (verify_qualified_release.mjs publicationOptions, which also
//     checks updater-policy admission and any evidence file's bytes);
//   - its source is an ancestor of this commit and of origin/master, and
//     passed a ci.yml run (a push or a full dispatch) in which every job ran;
//   - its qualificationRun is the successful release.yml dispatch of that
//     source whose qualification_version is the record's tag, and the tag
//     (if reserved) names the source.
// Publication (release.yml publish-qualified) re-verifies all of it and the
// frozen asset bytes before anything becomes public.
//
//   node scripts/ci_record_check.mjs docs/qualified-releases/vX.Y.Z.json...
//   node scripts/ci_record_check.mjs --newest   (the highest version's record)
import { execFileSync } from "node:child_process";
import { readdirSync, readFileSync } from "node:fs";
import { basename } from "node:path";
import { pathToFileURL } from "node:url";
import { publicationOptions, validateTag } from "./verify_qualified_release.mjs";
import { updateAppcast } from "./update_appcast.mjs";
import { dispatchFromLog, dispatchOf } from "./write_qualified_record.mjs";

const RECORD = /^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.json$/;
const POLICIES = ["informational", "workload-preserving-candidate", "workload-preserving-v1", "hvf-v1"];

export function channelFor(policy) {
    return policy === "workload-preserving-candidate" ? "qualification" : "stable";
}

export function feedFor(channel) {
    return channel === "qualification" ? "landing/qualification-appcast.xml" : "landing/appcast.xml";
}

// Shape and identity checks that need nothing but the record.
export function checkShape(path, record) {
    const name = basename(path);
    if (!RECORD.test(name)) throw new Error(`${path}: not a vX.Y.Z.json record name`);
    if (record?.tag !== name.slice(0, -".json".length)) throw new Error(`${path}: tag ${record?.tag} does not match the file name`);
    if (!POLICIES.includes(record.policy)) throw new Error(`${path}: unknown policy ${record.policy}`);
    if (!/^[0-9a-f]{40}$/.test(record.source ?? "")) throw new Error(`${path}: source must be a full commit SHA`);
    if (!Number.isSafeInteger(record.releaseID) || record.releaseID <= 0) throw new Error(`${path}: releaseID must be a positive integer`);
    if (!Number.isSafeInteger(record.qualificationRun) || record.qualificationRun <= 0) throw new Error(`${path}: qualificationRun must be a positive integer`);
    const assets = Object.entries(record.assets ?? {});
    if (!assets.length) throw new Error(`${path}: no frozen assets`);
    for (const [asset, frozen] of assets) {
        if (!Number.isSafeInteger(frozen?.id) || !Number.isSafeInteger(frozen?.size) || !/^[0-9a-f]{64}$/.test(frozen?.sha256 ?? "")) {
            throw new Error(`${path}: asset ${asset} must pin an integer id and size and a SHA-256`);
        }
    }
    for (const required of ["Micropod.dmg", "qualification-source.txt"]) {
        if (!record.assets[required]) throw new Error(`${path}: ${required} is not frozen`);
    }
    return channelFor(record.policy);
}

// The feed item publication would add, rendered without writing anything.
export function checkFeed(record, channel, repository = process.cwd()) {
    const feed = readFileSync(`${repository}/${feedFor(channel)}`, "utf8");
    return updateAppcast(feed, publicationOptions(record, channel, repository));
}

export function newestRecord(directory = "docs/qualified-releases") {
    const versions = readdirSync(directory).filter((name) => RECORD.test(name))
        .map((name) => ({ name, key: name.slice(1, -5).split(".").map(Number) }))
        .sort((a, b) => a.key[0] - b.key[0] || a.key[1] - b.key[1] || a.key[2] - b.key[2]);
    if (!versions.length) throw new Error(`no records in ${directory}`);
    return `${directory}/${versions.at(-1).name}`;
}

/// Whether a ci.yml run's jobs all ran and passed: none skipped on evidence,
/// except release-record, which only checks records.
export function everyJobRan(jobs) {
    return jobs.length > 0 && jobs.every((job) => job.name === "release-record" || job.conclusion === "success");
}

const run = (cmd, args) => execFileSync(cmd, args, { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"], maxBuffer: 16 << 20 });
const isAncestor = (source, ref) => {
    try { run("git", ["merge-base", "--is-ancestor", source, ref]); return true; } catch { return false; }
};

function checkRemote(path, record, repo) {
    const { source, tag, qualificationRun } = record;
    try { run("git", ["cat-file", "-e", `${source}^{commit}`]); } catch { throw new Error(`${path}: source ${source} is not in this repository's history`); }
    if (!isAncestor(source, "HEAD")) throw new Error(`${path}: source ${source} is not an ancestor of this commit`);
    if (!isAncestor(source, "origin/master")) throw new Error(`${path}: source ${source} is not on origin/master`);
    const ci = JSON.parse(run("gh", ["api", "-X", "GET", `repos/${repo}/actions/workflows/ci.yml/runs`,
        "-f", `head_sha=${source}`, "-f", "status=success", "-f", "per_page=20"]));
    const passed = (ci.workflow_runs ?? []).filter((r) => r.head_sha === source && r.conclusion === "success" &&
        (r.event === "push" || r.event === "workflow_dispatch"));
    const jobsOf = (id) => JSON.parse(run("gh", ["api", `repos/${repo}/actions/runs/${id}/jobs?per_page=100`])).jobs ?? [];
    if (!passed.some((r) => everyJobRan(jobsOf(r.id)))) {
        throw new Error(`${path}: no ci.yml run of the source ${source} ran every job and passed`);
    }
    const qualification = JSON.parse(run("gh", ["api", `repos/${repo}/actions/runs/${qualificationRun}`]));
    if (qualification.head_sha !== source || qualification.event !== "workflow_dispatch" ||
        qualification.path !== ".github/workflows/release.yml" || qualification.status !== "completed" ||
        qualification.conclusion !== "success") {
        throw new Error(`${path}: run ${qualificationRun} is not the successful release.yml qualification of ${source}`);
    }
    let dispatch = dispatchOf(qualification);
    if (!dispatch) {
        // A run from before release.yml's run-name: its publication-inputs log shows the inputs.
        const inputs = jobsOf(qualificationRun).find((job) => job.name === "publication-inputs" && job.status === "completed");
        if (inputs) dispatch = dispatchFromLog(run("gh", ["api", "--allow-escape-sequences", `repos/${repo}/actions/jobs/${inputs.id}/logs`]));
    }
    if (dispatch?.mode !== "qualification" || dispatch.version !== tag) {
        throw new Error(`${path}: run ${qualificationRun} was dispatched for ${dispatch ? `${dispatch.mode} of ${dispatch.version}` : "nothing it shows"}, not the qualification of ${tag}`);
    }
    validateTag(run("git", ["ls-remote", "origin", `refs/tags/${tag}`, `refs/tags/${tag}^{}`]), record);
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
    const repo = process.env.GITHUB_REPOSITORY || "castlemilk/micropod";
    let paths = process.argv.slice(2);
    if (paths.includes("--newest")) paths = [newestRecord()];
    if (!paths.length) {
        console.error("usage: ci_record_check.mjs <record.json>... | --newest");
        process.exit(2);
    }
    let failed = false;
    for (const path of paths) {
        try {
            const record = JSON.parse(readFileSync(path, "utf8"));
            const channel = checkShape(path, record);
            checkFeed(record, channel);
            checkRemote(path, record, repo);
            console.log(`${path}: ${record.tag} (${record.policy}, ${channel} feed) from ${record.source}: source passed a full ci.yml run, run ${record.qualificationRun} qualified it`);
        } catch (error) {
            failed = true;
            console.error(`::error file=${path}::${error.message.split("\n")[0]}`);
        }
    }
    process.exitCode = failed ? 1 : 0;
}
