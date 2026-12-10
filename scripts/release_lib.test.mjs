// Tests for scripts/release_lib.sh, the release scripts' GitHub helpers,
// against a fake `gh` that answers each call from a script of responses:
// waits that survive API errors but not a run GitHub does not know,
// retries that stop on permanent errors, byte-exact downloads, telling a
// qualification run from a publication run of the same commit by its
// dispatch inputs, and the full ci.yml run a release source needs.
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
const FAKE_GH = `#!/bin/bash
n=$(( $(cat "$FAKE_GH/count" 2>/dev/null || echo 0) + 1 ))
echo "$n" >"$FAKE_GH/count"
printf '%s\\n' "$*" >>"$FAKE_GH/calls"
r="$FAKE_GH/responses/$n"
[ ! -f "$r.out" ] || cat "$r.out"
[ ! -f "$r.err" ] || cat "$r.err" >&2
exit "$(cat "$r.code" 2>/dev/null || echo 0)"
`;

// responses: [{ out, err, code }] for gh's 1st, 2nd... call.
function withGh(responses, snippet, env = {}) {
    const dir = mkdtempSync(join(tmpdir(), "release-lib-"));
    try {
        mkdirSync(join(dir, "bin"));
        mkdirSync(join(dir, "responses"));
        writeFileSync(join(dir, "bin", "gh"), FAKE_GH);
        chmodSync(join(dir, "bin", "gh"), 0o755);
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
                RELEASE_POLL_INTERVAL: "0", RELEASE_RETRY_DELAY: "0", ...env,
            },
            timeout: 60_000,
        });
        assert.equal(result.error, undefined, `bash did not finish: ${result.error}`);
        let calls = [];
        try { calls = readFileSync(join(dir, "calls"), "utf8").trim().split("\n"); } catch { /* no calls */ }
        return { status: result.status, stdout: result.stdout, out: result.stdout.toString(), err: result.stderr.toString(), calls };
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
