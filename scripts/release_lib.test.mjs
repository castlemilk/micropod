// Tests for scripts/release_lib.sh, the release scripts' GitHub helpers,
// against a fake `gh` that answers each call from a script of responses:
// waits that survive API errors, retries that stop on permanent errors,
// byte-exact downloads, and the qualification run lookup that missed
// v0.14.5's run (it compared against the release's created_at, which is the
// commit's date, not the draft's).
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

// v0.14.5, as GitHub reported it.
const source = "673c9bca0cca903c90ab795a2f52b5bf68d720b6";
const release = {
    tag_name: "v0.14.5", draft: true, target_commitish: source,
    created_at: "2026-12-04T00:26:11Z", // the commit's date
    assets: [
        { name: "Micropod.dmg", created_at: "2026-12-04T01:16:32Z" },
        { name: "qualification-source.txt", created_at: "2026-12-04T01:16:33Z" },
    ],
};
const run = (id, over) => ({
    id, head_sha: source, event: "workflow_dispatch", status: "completed", conclusion: "success", ...over,
});
const runs = {
    workflow_runs: [
        run(47239381670, { created_at: "2026-12-04T00:54:16Z", run_started_at: "2026-12-04T00:54:16Z", updated_at: "2026-12-04T01:23:22Z" }),
        // A publication run queued behind it (release.yml's concurrency group):
        // created before the draft, started after it.
        run(47240000000, { created_at: "2026-12-04T01:00:00Z", run_started_at: "2026-12-04T01:23:30Z", updated_at: "2026-12-04T01:30:00Z" }),
        run(47230000000, { conclusion: "failure", created_at: "2026-12-04T00:40:00Z", run_started_at: "2026-12-04T00:40:00Z", updated_at: "2026-12-04T01:20:00Z" }),
        run(47220000000, { created_at: "2026-12-03T00:40:00Z", run_started_at: "2026-12-03T00:40:00Z", updated_at: "2026-12-03T01:20:00Z" }),
    ],
};

function lookup(snippet) {
    const dir = mkdtempSync(join(tmpdir(), "release-lookup-"));
    try {
        writeFileSync(join(dir, "release.json"), JSON.stringify(release));
        writeFileSync(join(dir, "runs.json"), JSON.stringify(runs));
        return withGh([], `cd "${dir}"\n${snippet}`).out.trim();
    } finally { rmSync(dir, { recursive: true, force: true }); }
}

test("the draft was made when qualification-source.txt was uploaded", () => {
    assert.equal(lookup("release_drafted_at release.json"), "2026-12-04T01:16:33Z");
});

test("the qualification run is the one running when the draft was made", () => {
    assert.equal(lookup(`release_pick_qualification_run runs.json ${source} "$(release_drafted_at release.json)"`), "47239381670");
});

test("the release's created_at (the commit date) matches no run, as v0.14.5 found", () => {
    assert.equal(lookup(`release_pick_qualification_run runs.json ${source} "$(jq -r .created_at release.json)"`), "");
});

test("an ambiguous or foreign lookup names no run", () => {
    assert.equal(lookup(`release_pick_qualification_run runs.json ${"b".repeat(40)} 2026-12-04T01:16:33Z`), "");
    // At 01:25 only the queued publication run was running: a window, not a guess.
    assert.equal(lookup(`release_pick_qualification_run runs.json ${source} 2026-12-04T01:25:00Z`), "47240000000");
});
