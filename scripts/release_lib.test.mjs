// Tests for scripts/release_lib.sh, the release scripts' GitHub helpers,
// against a fake `gh` that answers each call from a script of responses:
// waits that survive API errors but not a run GitHub does not know,
// retries that stop on permanent errors, byte-exact downloads, telling a
// qualification run from a publication run of the same commit by its
// dispatch inputs, the full ci.yml run a release source needs, polls that
// slow down while a run waits for an approval and wait out a rate limit, and
// a rerun of release_publish.sh that takes up the publication already going
// rather than dispatching another.
//
//   node --test scripts/release_lib.test.mjs
import { test } from "node:test";
import assert from "node:assert/strict";
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { spawnSync } from "node:child_process";

const LIB = fileURLToPath(new URL("./release_lib.sh", import.meta.url));
const PUBLISH = fileURLToPath(new URL("./release_publish.sh", import.meta.url));
const FAKE_GH = `#!/bin/bash
n=$(( $(cat "$FAKE_GH/count" 2>/dev/null || echo 0) + 1 ))
echo "$n" >"$FAKE_GH/count"
printf '%s\\n' "$*" >>"$FAKE_GH/calls"
r="$FAKE_GH/responses/$n"
[ ! -f "$r.out" ] || cat "$r.out"
[ ! -f "$r.err" ] || cat "$r.err" >&2
exit "$(cat "$r.code" 2>/dev/null || echo 0)"
`;
// Records each wait instead of waiting.
const FAKE_SLEEP = `#!/bin/bash
printf '%s\\n' "$1" >>"$FAKE_GH/sleeps"
`;

// responses: [{ out, err, code }] for gh's 1st, 2nd... call.
function withGh(responses, snippet, env = {}) {
    const dir = mkdtempSync(join(tmpdir(), "release-lib-"));
    try {
        mkdirSync(join(dir, "bin"));
        mkdirSync(join(dir, "responses"));
        writeFileSync(join(dir, "bin", "gh"), FAKE_GH);
        chmodSync(join(dir, "bin", "gh"), 0o755);
        writeFileSync(join(dir, "bin", "sleep"), FAKE_SLEEP);
        chmodSync(join(dir, "bin", "sleep"), 0o755);
        responses.forEach((r, i) => {
            if (r.out !== undefined) writeFileSync(join(dir, "responses", `${i + 1}.out`), r.out);
            if (r.err !== undefined) writeFileSync(join(dir, "responses", `${i + 1}.err`), r.err);
            writeFileSync(join(dir, "responses", `${i + 1}.code`), String(r.code ?? 0));
        });
        // bash reads ~/.bashrc when its stdin is a socket, as node's pipes
        // are, and the GitHub macOS image's ~/.bashrc resets PATH: the real
        // gh then answered every call. This HOME's ~/.bashrc does the same,
        // so every test proves the script restores the PATH it was given.
        mkdirSync(join(dir, "home"));
        writeFileSync(join(dir, "home", ".bashrc"), "export PATH=/usr/bin:/bin\n");
        const path = `${join(dir, "bin")}:${process.env.PATH}`;
        const script = `export PATH="$TEST_PATH"\nset -euo pipefail\nsource "${LIB}"\n${snippet}`;
        const result = spawnSync("/bin/bash", ["-c", script], {
            env: {
                PATH: path, TEST_PATH: path, HOME: join(dir, "home"), TMPDIR: dir, FAKE_GH: dir,
                RELEASE_POLL_INTERVAL: "0", RELEASE_APPROVAL_POLL_INTERVAL: "0", RELEASE_RETRY_DELAY: "0",
                RELEASE_RATE_LIMIT_MIN_WAIT: "0", ...env,
            },
            timeout: 180_000,
        });
        assert.equal(result.error, undefined, `bash did not finish: ${result.error}`);
        let calls = [];
        try { calls = readFileSync(join(dir, "calls"), "utf8").trim().split("\n"); } catch { /* no calls */ }
        let sleeps = [];
        try { sleeps = readFileSync(join(dir, "sleeps"), "utf8").trim().split("\n").map(Number); } catch { /* none */ }
        return { status: result.status, stdout: result.stdout, out: result.stdout.toString(), err: result.stderr.toString(), calls, sleeps };
    } finally {
        rmSync(dir, { recursive: true, force: true });
    }
}

const view = (status, conclusion = "") => ({ out: JSON.stringify({ status, conclusion }) });
const bad = { err: "HTTP 502: failed to get jobs (https://api.github.com/...)", code: 1 };

test("a wait survives transient API errors and returns when the run succeeds", () => {
    const r = withGh([bad, view("in_progress"), bad, bad, view("completed", "success")],
        'release_wait_run castlemilk/micropod 47239381670; echo "rc=$?"');
    assert.equal(r.status, 0, r.err);
    assert.match(r.out, /run 47239381670: in_progress/);
    assert.match(r.out, /Run 47239381670 succeeded\nrc=0/);
    assert.match(r.err, /GitHub API error 1 while polling/);
    assert.match(r.err, /GitHub API error 2 while polling/);
    assert.equal(r.calls.length, 5);
    assert.ok(r.calls.every((c) => c.startsWith("run view 47239381670 -R castlemilk/micropod --json status,conclusion")));
});

test("a failed run is reported with its URL and failing jobs", () => {
    const r = withGh([view("completed", "failure"), { out: "!!   job release: failure https://github.com/x/1\n" }],
        'rc=0; release_wait_run castlemilk/micropod 42 || rc=$?; echo "rc=$rc"');
    assert.equal(r.status, 0);
    assert.match(r.out, /rc=1/);
    assert.match(r.err, /run 42 concluded 'failure': https:\/\/github\.com\/castlemilk\/micropod\/actions\/runs\/42/);
    assert.match(r.err, /job release: failure/);
    assert.match(r.calls[1], /^run view 42 -R castlemilk\/micropod --json jobs --jq/);
});

test("a wait gives up after its bounded time, naming the run and how to resume", () => {
    const r = withGh([bad, bad, bad], 'rc=0; release_wait_run castlemilk/micropod 7 || rc=$?; echo "rc=$rc"',
        { RELEASE_WAIT_TIMEOUT: "0" });
    assert.match(r.out, /rc=2/);
    assert.match(r.err, /gave up waiting .* the run continues: https:\/\/github\.com\/castlemilk\/micropod\/actions\/runs\/7/);
    assert.match(r.err, /rerun the same command to resume/);
});

test("a read is retried after a transient failure", () => {
    const r = withGh([bad, { out: "ok\n" }], "gh_retry api repos/x");
    assert.equal(r.status, 0, r.err);
    assert.equal(r.out, "ok\n");
    assert.equal(r.calls.length, 2);
});

test("a read that cannot succeed is not retried", () => {
    for (const err of ["HTTP 404: Not Found (https://api.github.com/repos/x)", "HTTP 401: Bad credentials"]) {
        const r = withGh([{ err, code: 1 }, { out: "unused" }], 'rc=0; gh_retry api repos/x || rc=$?; echo "rc=$rc"');
        assert.match(r.out, /^rc=1$/m);
        assert.equal(r.calls.length, 1, err);
    }
});

test("retries stop after RELEASE_API_ATTEMPTS and pass the error on", () => {
    const r = withGh([bad, bad, bad, { out: "late" }], 'rc=0; gh_retry api repos/x || rc=$?; echo "rc=$rc"',
        { RELEASE_API_ATTEMPTS: "3" });
    assert.match(r.out, /^rc=1$/m);
    assert.equal(r.calls.length, 3);
    assert.match(r.err, /HTTP 502/);
});

test("downloads pass through byte for byte", () => {
    const bytes = "\u0000\u0001binary\u0000\n\n";
    const r = withGh([{ out: bytes }], "gh_retry api -H 'Accept: application/octet-stream' repos/x/releases/assets/1");
    assert.equal(r.status, 0, r.err);
    assert.deepEqual(r.stdout, Buffer.from(bytes));
});

test("a dispatched run is found once it appears", () => {
    const r = withGh([{ out: "" }, bad, { out: "47239381670\n" }],
        "release_find_new_run castlemilk/micropod release.yml 673c9bca workflow_dispatch 47236244191");
    assert.equal(r.out.trim(), "47239381670");
    assert.match(r.calls[0], /run list -R castlemilk\/micropod --workflow release\.yml --commit 673c9bca --event workflow_dispatch/);
    assert.match(r.calls[0], /select\(\.databaseId > 47236244191\)/);
});

test("a run GitHub does not know ends the wait after the grace period, not after hours", () => {
    const missing = { err: "HTTP 404: Not Found (https://api.github.com/repos/castlemilk/micropod/actions/runs/9)", code: 1 };
    const gone = withGh([missing, missing, missing], 'rc=0; release_wait_run castlemilk/micropod 9 || rc=$?; echo "rc=$rc"',
        { RELEASE_NOT_FOUND_GRACE: "0" });
    assert.match(gone.out, /rc=1/);
    assert.match(gone.err, /GitHub has no run 9 in castlemilk\/micropod/);
    assert.equal(gone.calls.length, 1);
    // Inside the grace a 404 is one more missed poll (a new run can 404 at first).
    const late = withGh([missing, view("queued"), view("completed", "success")], "release_wait_run castlemilk/micropod 9");
    assert.equal(late.status, 0, late.err);
    assert.match(late.out, /Run 9 succeeded/);
});

// A publication-inputs job log, as GitHub serves it.
const inputsLog = (qualification, publication) => [
    "2026-12-04T03:59:35.0896972Z ##[group]Run set -euo pipefail",
    '2026-12-04T03:59:35.1313805Z if [ -n "$QUALIFICATION" ] && [ -z "$PUBLICATION" ]; then version="$QUALIFICATION"',
    "2026-12-04T03:59:35.1349709Z env:",
    `2026-12-04T03:59:35.1350127Z   QUALIFICATION: ${qualification}`,
    `2026-12-04T03:59:35.1350614Z   PUBLICATION: ${publication}`,
    "2026-12-04T03:59:35.1351000Z ##[endgroup]",
].join("\n") + "\n";

test("a dispatch's purpose comes from its run-name, without another call", () => {
    for (const [title, purpose] of [["Qualify v0.14.7", "qualification v0.14.7"], ["Publish v0.14.7", "publication v0.14.7"]]) {
        const r = withGh([], `release_run_dispatch castlemilk/micropod 5 "${title}"`);
        assert.equal(r.out.trim(), purpose);
        assert.equal(r.calls.length, 0);
    }
    assert.equal(withGh([], 'release_run_dispatch castlemilk/micropod 5 "Qualify v01.2.3"; echo "[$?]"').out.trim(),
        "[0]", "a run-name that names no canonical version tells nothing, and a legacy lookup finds no job");
});

test("a run from before the run-name is told by its publication-inputs log", () => {
    const qualification = withGh([{ out: "144807447953\n" }, { out: inputsLog("v0.14.6", "") }],
        "release_run_dispatch castlemilk/micropod 47263060115 Release");
    assert.equal(qualification.out.trim(), "qualification v0.14.6");
    assert.match(qualification.calls[0], /actions\/runs\/47263060115\/jobs/);
    assert.match(qualification.calls[1], /actions\/jobs\/144807447953\/logs/);
    const publication = withGh([{ out: "144829632449\n" }, { out: inputsLog("", "v0.14.6") }],
        "release_run_dispatch castlemilk/micropod 47269887657 Release");
    assert.equal(publication.out.trim(), "publication v0.14.6");
    // Its publication-inputs job has not finished: nothing can be told yet.
    assert.equal(withGh([{ out: "" }], "release_run_dispatch castlemilk/micropod 1 Release").out, "");
    assert.equal(withGh([{ out: "1\n" }, { out: inputsLog("v0.14.6", "v0.14.6") }], "release_run_dispatch castlemilk/micropod 1 Release").out, "");
});

test("a new run's purpose is waited for until GitHub shows its title", () => {
    // Just dispatched: the run is listed under the workflow's name and its
    // publication-inputs job has not finished, twice; then the run-name shows.
    const r = withGh([{ out: "Release\n" }, { out: "" }, { out: "Release\n" }, { out: "" }, { out: "Qualify v0.21.0\n" }],
        "release_await_dispatch castlemilk/micropod 47400000001", { RELEASE_PURPOSE_POLL: "0" });
    assert.equal(r.status, 0, r.err);
    assert.equal(r.out, "qualification v0.21.0\n");
    assert.equal(r.calls.length, 5);
    assert.match(r.calls[0], /actions\/runs\/47400000001 --jq/);
    assert.match(r.calls[1], /actions\/runs\/47400000001\/jobs/);
    assert.match(r.calls[4], /actions\/runs\/47400000001 --jq/);
    assert.equal(r.err.match(/has no title yet/g)?.length, 1, r.err);
    assert.match(r.err, /run 47400000001 has no title yet; waiting up to 120s/);
});

test("a run that tells its purpose at once is not waited for", () => {
    for (const [title, purpose] of [["Qualify v0.21.0", "qualification v0.21.0"], ["Publish v0.21.0", "publication v0.21.0"]]) {
        const r = withGh([], `release_await_dispatch castlemilk/micropod 5 "${title}"`, { RELEASE_PURPOSE_POLL: "0" });
        assert.equal(r.out, `${purpose}\n`);
        assert.equal(r.calls.length, 0);
        assert.equal(r.err, "");
    }
});

test("a purpose that never shows ends the wait after RELEASE_PURPOSE_WAIT, telling nothing", () => {
    const r = withGh([{ out: "Release\n" }, { out: "" }, { out: "Qualify v0.21.0\n" }],
        'release_await_dispatch castlemilk/micropod 6; echo "[$?]"', { RELEASE_PURPOSE_WAIT: "0", RELEASE_PURPOSE_POLL: "0" });
    assert.equal(r.out, "[0]\n");
    assert.equal(r.calls.length, 2, "one look, no polls once the wait is spent");
});

test("release_qualify.sh waits for the purpose of the run it dispatched and of one it resumes", () => {
    const script = readFileSync(fileURLToPath(new URL("./release_qualify.sh", import.meta.url)), "utf8");
    assert.match(script, /purpose="\$\(release_await_dispatch "\$REPO" "\$RUN_ID"\)"/);
    assert.match(script, /purpose="\$\(release_await_dispatch "\$REPO" "\$run" "\$title"\)"/);
    assert.doesNotMatch(script, /release_run_dispatch "\$REPO"/, "no look at a run's purpose that does not wait for it");
});

test("a qualification is never a publication run of the same commit", () => {
    const runs = [
        ["47300000003", "in_progress", "none", "Publish v0.14.7"],
        ["47300000002", "completed", "success", "Qualify v0.14.7"],
        ["47300000001", "completed", "success", "Qualify v0.14.6"],
        ["47263060115", "completed", "success", "Release"],
    ].map((fields) => fields.join("\t")).join("\n") + "\n";
    const r = withGh([{ out: runs }, { out: "144807447953\n" }, { out: inputsLog("v0.14.7", "") }],
        "release_qualification_runs castlemilk/micropod 2baaf607 v0.14.7");
    assert.equal(r.status, 0, r.err);
    assert.deepEqual(r.out.trim().split("\n"), ["47300000002 completed success", "47263060115 completed success"]);
    assert.match(r.calls[0], /release\.yml\/runs\?event=workflow_dispatch&head_sha=2baaf607/);
});

test("a release source needs a ci.yml run in which every job ran", () => {
    const jobs = (over) => JSON.stringify({ jobs: [
        { name: "changes", conclusion: "success" }, { name: "release-record", conclusion: "skipped" },
        { name: "build-test (part 1)", conclusion: "success" }, { name: "vmm-rust", conclusion: "success" }, ...over] });
    const skippedSwift = jobs([{ name: "build-test (part 2)", conclusion: "skipped" }]);
    const full = withGh([{ out: "11\n12\n" }, { out: skippedSwift }, { out: jobs([]) }], "release_ci_full_run castlemilk/micropod abc");
    assert.equal(full.out.trim(), "12");
    assert.match(full.calls[0], /ci\.yml\/runs\?head_sha=abc&status=success/);
    const none = withGh([{ out: "11\n" }, { out: skippedSwift }], "release_ci_full_run castlemilk/micropod abc");
    assert.equal(none.out, "");
});

// GitHub's answers when a rate limit stops a call, as gh prints them.
const rateLimited = { err: "HTTP 403: API rate limit exceeded for user ID 1. (https://api.github.com/repos/x)", code: 1 };
const secondaryLimited = { err: "HTTP 403: You have exceeded a secondary rate limit. Please wait a few minutes before you try again.", code: 1 };
// `gh api rate_limit --jq '.resources.core | "\(.remaining) \(.reset)"'`, its reset in seconds from now.
const coreLimit = (remaining, resetIn) => ({ out: `${remaining} ${Math.floor(Date.now() / 1000) + resetIn}\n` });

test("a wait asks every minute, and every five while the run waits for an approval", () => {
    const r = withGh([view("waiting"), view("waiting"), view("in_progress"), view("completed", "success")],
        "release_wait_run castlemilk/micropod 48557227509", { RELEASE_POLL_INTERVAL: "60", RELEASE_APPROVAL_POLL_INTERVAL: "300" });
    assert.equal(r.status, 0, r.err);
    assert.deepEqual(r.sleeps, [300, 300, 60]);
    assert.equal(r.out.match(/waiting for a deployment approval/g)?.length, 1);
    // The defaults are the gentle ones.
    const defaults = withGh([view("waiting"), view("queued"), view("completed", "success")],
        "release_wait_run castlemilk/micropod 48557227509", { RELEASE_POLL_INTERVAL: undefined, RELEASE_APPROVAL_POLL_INTERVAL: undefined });
    assert.deepEqual(defaults.sleeps, [300, 60]);
});

test("a wait never sleeps past its end", () => {
    const r = withGh([view("waiting"), view("completed", "success")], "release_wait_run castlemilk/micropod 7",
        { RELEASE_APPROVAL_POLL_INTERVAL: "300", RELEASE_WAIT_TIMEOUT: "100" });
    assert.equal(r.status, 0, r.err);
    assert.equal(r.sleeps.length, 1);
    assert.ok(r.sleeps[0] <= 100 && r.sleeps[0] >= 50, `slept ${r.sleeps[0]}`);
});

test("a rate-limited poll waits until the limit resets and is no API error", () => {
    const r = withGh([view("in_progress"), rateLimited, coreLimit(0, 600), view("completed", "success")],
        "release_wait_run castlemilk/micropod 9", { RELEASE_POLL_INTERVAL: "60" });
    assert.equal(r.status, 0, r.err);
    assert.equal(r.sleeps.length, 2);
    assert.equal(r.sleeps[0], 60);
    assert.ok(r.sleeps[1] >= 500 && r.sleeps[1] <= 601, `waited ${r.sleeps[1]}s for a reset 600s away`);
    assert.match(r.calls[2], /^api rate_limit --jq/);
    assert.match(r.err, /GitHub's rate limit stops polling run 9; waiting [0-9]+s for it to reset/);
    assert.doesNotMatch(r.err, /GitHub API error/);
    // A secondary limit names no reset: RELEASE_RATE_LIMIT_MIN_WAIT.
    const secondary = withGh([secondaryLimited, coreLimit(4999, 3000), view("completed", "success")],
        "release_wait_run castlemilk/micropod 9", { RELEASE_RATE_LIMIT_MIN_WAIT: "60" });
    assert.equal(secondary.status, 0, secondary.err);
    assert.deepEqual(secondary.sleeps, [60]);
    // A reset hours away is waited for an hour at most.
    const far = withGh([rateLimited, coreLimit(0, 7200), view("completed", "success")], "release_wait_run castlemilk/micropod 9");
    assert.deepEqual(far.sleeps, [3600]);
});

test("a read that hits the rate limit waits for the reset without spending an attempt", () => {
    const r = withGh([rateLimited, coreLimit(0, 30), { out: "ok\n" }], "gh_retry api repos/x", { RELEASE_API_ATTEMPTS: "1" });
    assert.equal(r.status, 0, r.err);
    assert.equal(r.out, "ok\n");
    assert.equal(r.sleeps.length, 1);
    assert.ok(r.sleeps[0] >= 25 && r.sleeps[0] <= 31, `waited ${r.sleeps[0]}s`);
    assert.match(r.err, /hit GitHub's rate limit; waiting [0-9]+s for it to reset/);
    // A limit that outlasts RELEASE_RATE_LIMIT_MAX_WAIT in all is an error again.
    const stuck = withGh([rateLimited, coreLimit(0, 3600), rateLimited, { out: "late" }],
        'rc=0; gh_retry api repos/x || rc=$?; echo "rc=$rc"', { RELEASE_API_ATTEMPTS: "1", RELEASE_RATE_LIMIT_MAX_WAIT: "5" });
    assert.match(stuck.out, /^rc=1$/m);
    assert.deepEqual(stuck.sleeps, [5]);
    assert.equal(stuck.calls.length, 3);
});

// A release.yml dispatch of the commit, as release_publication_run's --jq lists it.
const dispatch = (id, status, conclusion, title) => [id, status, conclusion, title].join("\t");

test("a publication still going is taken up whatever its status and age", () => {
    for (const status of ["queued", "in_progress", "waiting", "pending", "requested"]) {
        const r = withGh([{ out: dispatch("48557227509", status, "none", "Publish v0.22.0") + "\n" }],
            "release_publication_run castlemilk/micropod b1f246c3d3 v0.22.0");
        assert.equal(r.status, 0, r.err);
        assert.equal(r.out, `48557227509 ${status} none\n`, status);
        assert.equal(r.calls.length, 1, "a run-name tells the purpose without another call");
        // No time window, no status filter: every dispatch of the commit on master.
        assert.match(r.calls[0], /^api repos\/castlemilk\/micropod\/actions\/workflows\/release\.yml\/runs\?event=workflow_dispatch&head_sha=b1f246c3d3&per_page=50 --jq /);
        assert.match(r.calls[0], /select\(\.head_branch == "master"\)/);
        assert.doesNotMatch(r.calls[0], /created|status=/);
    }
});

test("of several publications still going, the oldest is taken up and the others named", () => {
    // 2026-12-10: the first waited hours for its approval; two reruns
    // dispatched again, pending behind it in the release concurrency group.
    const runs = [
        dispatch("48658654345", "pending", "none", "Publish v0.22.0"),
        dispatch("48600000000", "in_progress", "none", "Qualify v0.23.0"),
        dispatch("48581514677", "pending", "none", "Publish v0.22.0"),
        dispatch("48557227509", "waiting", "none", "Publish v0.22.0"),
    ].join("\n") + "\n";
    const r = withGh([{ out: runs }], "release_publication_run castlemilk/micropod b1f246c3d3 v0.22.0");
    assert.equal(r.status, 0, r.err);
    assert.equal(r.out, "48557227509 waiting none\n");
    assert.match(r.err, /more publication runs of v0\.22\.0 from b1f246c3d3 are going: 48658654345 48581514677; taking up the oldest, 48557227509/);
});

test("a publication that succeeded is taken up; one of another version or a qualification is not", () => {
    const runs = [
        dispatch("48700000003", "in_progress", "none", "Publish v0.21.0"),
        dispatch("48700000002", "in_progress", "none", "Qualify v0.22.0"),
        dispatch("48700000001", "completed", "cancelled", "Publish v0.22.0"),
        dispatch("48557227509", "completed", "success", "Publish v0.22.0"),
        dispatch("48500000000", "completed", "success", "Publish v0.22.0"),
    ].join("\n") + "\n";
    const r = withGh([{ out: runs }], "release_publication_run castlemilk/micropod b1f246c3d3 v0.22.0");
    assert.equal(r.status, 0, r.err);
    assert.equal(r.out, "48557227509 completed success\n");
});

test("only publications that failed or were cancelled, or none, call for a dispatch", () => {
    for (const runs of [
        dispatch("2", "completed", "cancelled", "Publish v0.22.0") + "\n" + dispatch("1", "completed", "failure", "Publish v0.22.0") + "\n",
        dispatch("3", "completed", "success", "Qualify v0.22.0") + "\n",
        "",
    ]) {
        const r = withGh([{ out: runs }], 'release_publication_run castlemilk/micropod b1f246c3d3 v0.22.0; echo "rc=$?"');
        assert.equal(r.out, "rc=0\n", runs);
    }
});

test("a publication lookup that cannot tell fails rather than let a duplicate be dispatched", () => {
    // A run still going that has not shown its title, nor its inputs, in time.
    const untitled = withGh([{ out: dispatch("48700000009", "queued", "none", "Release") + "\n" }, { out: "" }],
        'rc=0; release_publication_run castlemilk/micropod b1f246c3d3 v0.22.0 || rc=$?; echo "rc=$rc"', { RELEASE_PURPOSE_WAIT: "0" });
    assert.equal(untitled.out, "rc=1\n");
    assert.match(untitled.err, /run https:\/\/github\.com\/castlemilk\/micropod\/actions\/runs\/48700000009 of b1f246c3d3 has not shown what it is for yet/);
    // The runs cannot be listed.
    const unlisted = withGh([bad], 'rc=0; release_publication_run castlemilk/micropod b1f246c3d3 v0.22.0 || rc=$?; echo "rc=$rc"',
        { RELEASE_API_ATTEMPTS: "1" });
    assert.equal(unlisted.out, "rc=1\n");
    assert.match(unlisted.err, /could not list the release\.yml dispatches of b1f246c3d3/);
});

// A master holding v0.22.0's reviewed record, pushed to a local origin:
// what release_publish.sh reads with git. Its gh calls go to the fake gh, for
// a repository that does not exist.
function publishFixture(t) {
    const dir = mkdtempSync(join(tmpdir(), "release-publish-"));
    t.after(() => rmSync(dir, { recursive: true, force: true }));
    const work = join(dir, "work");
    const env = { ...process.env, HOME: dir, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_NOSYSTEM: "1" };
    const git = (...args) => {
        const r = spawnSync("git", args, { cwd: work, env, encoding: "utf8" });
        assert.equal(r.status, 0, `git ${args.join(" ")}: ${r.stderr}`);
        return r.stdout.trim();
    };
    mkdirSync(join(work, "docs", "qualified-releases"), { recursive: true });
    writeFileSync(join(work, "docs", "qualified-releases", "v0.22.0.json"), JSON.stringify({ policy: "stable" }));
    git("init", "-q", "--bare", join(dir, "origin.git"));
    git("init", "-q");
    git("checkout", "-q", "-b", "master");
    git("add", ".");
    git("-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "record");
    git("remote", "add", "origin", join(dir, "origin.git"));
    git("push", "-q", "origin", "master");
    const sha = git("rev-parse", "HEAD");
    // ci.yml is not running, and passed on the record's commit.
    const ciPassed = [{ out: "" }, { out: JSON.stringify([{ headSha: sha, status: "completed", conclusion: "success" }]) }];
    const run = (responses, args = "--no-watch", env = {}) => withGh([...ciPassed, ...responses],
        `cd "${work}"\nrc=0; bash "${PUBLISH}" --repo example-owner/no-such-repo ${args} 0.22.0 </dev/null || rc=$?; echo "rc=$rc"`, env);
    return { sha, run };
}

const dispatched = (calls) => calls.filter((c) => c.startsWith("workflow run"));

test("release_publish.sh rerun takes up the publication waiting for its approval instead of dispatching", (t) => {
    const { sha, run } = publishFixture(t);
    const r = run([{ out: dispatch("48557227509", "waiting", "none", "Publish v0.22.0") + "\n" }]);
    assert.match(r.out, /rc=0\n$/, r.err);
    assert.deepEqual(dispatched(r.calls), []);
    assert.match(r.calls[2], new RegExp(`release\\.yml/runs\\?event=workflow_dispatch&head_sha=${sha}&per_page=50`));
    assert.match(r.out, new RegExp(`Publication run 48557227509 of v0\\.22\\.0 \\(stable -> stable feed\\) from master ${sha} is already waiting; waiting for it instead of dispatching`));
    // Watching, it waits for that run, which then succeeds; the feed check follows.
    const watched = run([{ out: dispatch("48557227509", "waiting", "none", "Publish v0.22.0") + "\n" }, view("completed", "success")],
        "", { RELEASE_POLL_INTERVAL: "0" });
    assert.deepEqual(dispatched(watched.calls), []);
    assert.match(watched.calls[3], /^run view 48557227509 -R example-owner\/no-such-repo --json status,conclusion/);
    assert.match(watched.out, /Run 48557227509 succeeded\n==> Checking GitHub Release v0\.22\.0 on example-owner\/no-such-repo/);
});

test("release_publish.sh rerun after a publication succeeded verifies rather than dispatching", (t) => {
    const { run } = publishFixture(t);
    const r = run([{ out: dispatch("48557227509", "completed", "success", "Publish v0.22.0") + "\n" }]);
    assert.match(r.out, /rc=0\n$/, r.err);
    assert.deepEqual(dispatched(r.calls), []);
    assert.match(r.out, /Publication run 48557227509 of v0\.22\.0 .* already succeeded; verifying instead of dispatching/);
});

test("release_publish.sh dispatches when every earlier publication failed or was cancelled", (t) => {
    const { run } = publishFixture(t);
    const runs = dispatch("48581514677", "completed", "cancelled", "Publish v0.22.0") + "\n" +
        dispatch("48557227509", "completed", "failure", "Publish v0.22.0") + "\n";
    const r = run([{ out: runs }, { out: "48681599887\n" }, { out: "" }]);
    assert.match(r.out, /rc=0\n$/, r.err);
    assert.deepEqual(dispatched(r.calls), ["workflow run release.yml -R example-owner/no-such-repo --ref master -f publication_version=v0.22.0"]);
    assert.match(r.out, /Dispatching publication of v0\.22\.0 \(stable -> stable feed\)/);
});

test("release_publish.sh dispatches nothing when it cannot tell whether a publication is going", (t) => {
    const { run } = publishFixture(t);
    const r = run([bad], "--no-watch", { RELEASE_API_ATTEMPTS: "1" });
    assert.match(r.out, /rc=1\n$/);
    assert.deepEqual(dispatched(r.calls), []);
    assert.match(r.err, /could not tell whether a publication of v0\.22\.0 .* is already going; nothing dispatched/);
});
