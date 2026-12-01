import assert from "node:assert/strict";
import { test } from "node:test";
import { spawnSync } from "node:child_process";
import { chmodSync, mkdtempSync, readFileSync, rmSync, writeFileSync, mkdirSync, existsSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const script = new URL("./rig_cutover_hvf.sh", import.meta.url).pathname;

/// Runs the script against stub commands that log their arguments. `fail`
/// names a stubbed command line (prefix) that exits 1.
function run(args, { fail = "", version = "micropod 0.14.1 (3843eb93cdec)", staged = false } = {}) {
    const root = mkdtempSync(join(tmpdir(), "micropod-cutover-test-"));
    try {
        const bin = join(root, "bin");
        const home = join(root, "home");
        mkdirSync(bin);
        mkdirSync(home);
        const log = join(root, "calls.log");
        const stub = (name, body = "") => {
            writeFileSync(join(bin, name), `#!/bin/bash
line="${name} $*"
echo "$line" >> "${log}"
case "$line" in "${fail}"*) [ -n "${fail}" ] && exit 1 ;; esac
${body}
exit 0
`);
            chmodSync(join(bin, name), 0o755);
        };
        stub("micropod", `[ "$1" = version ] && echo "${version}"
[ "$1 $2" = "update status" ] && [ "$3" = --json ] && echo '{"app":{"readyToInstall":${staged}}}'`);
        stub("docker");
        stub("codesign");
        stub("osascript");
        stub("open");
        stub("zstd");
        const result = spawnSync("/bin/bash", [script, ...args], {
            encoding: "utf8",
            env: { PATH: `${bin}:/usr/bin:/bin`, HOME: home, MICROPOD: "micropod", CUTOVER_QUIT_WAIT: "0" },
        });
        const calls = existsSync(log) ? readFileSync(log, "utf8").trim().split("\n") : [];
        return { status: result.status, stdout: result.stdout, stderr: result.stderr, calls };
    } finally { rmSync(root, { recursive: true }); }
}

const mutating = (calls) => calls.filter((c) =>
    /^micropod (setup(?! --dry-run)|machine (disk grow|autostart|stop)|runtime (use|enable|disable)|docker (un)?install)|^osascript|^open /.test(c));

test("a dry run prints every convert step and changes nothing", () => {
    const { status, stdout, calls } = run(["convert"]);
    assert.equal(status, 0, stdout);
    for (const line of [
        "+ micropod setup --cpus 12 --memory-mib 32768 --cache-disk-size 64g --no-start",
        "+ micropod machine disk grow --os 128g",
        "+ micropod machine autostart on",
        "+ micropod docker install --use",
        "+ micropod runtime use hvf",
        "+ micropod runtime disable apple",
    ]) assert.ok(stdout.includes(line), `missing ${line}\n${stdout}`);
    assert.deepEqual(mutating(calls), []);
});

test("convert --execute runs the steps in order", () => {
    const { status, stdout, calls } = run(["convert", "--execute", "--cpus", "8", "--os-disk", "96g"]);
    assert.equal(status, 0, stdout);
    assert.deepEqual(mutating(calls), [
        "micropod setup --cpus 8 --memory-mib 32768 --cache-disk-size 64g --no-start",
        "micropod machine disk grow --os 96g",
        "micropod machine autostart on",
        "micropod docker install --use",
        "micropod runtime use hvf",
        "micropod runtime disable apple",
        "osascript -e tell application id \"com.skunkworq.micropod\" to quit",
        "open -g /Applications/Micropod.app",
    ]);
    // The machine's Docker API answered before the default runtime moved.
    assert.ok(calls.indexOf(calls.find((c) => c.startsWith("docker -H unix://"))) < calls.indexOf("micropod runtime use hvf"));
});

test("convert stops at the first failed step", () => {
    const { status, stdout, calls } = run(["convert", "--execute"], { fail: "micropod machine disk grow" });
    assert.equal(status, 1);
    assert.match(stdout, /!! failed: micropod machine disk grow --os 128g/);
    assert.ok(!calls.some((c) => c.startsWith("micropod machine autostart")), calls.join("\n"));
    assert.ok(!calls.some((c) => c.startsWith("micropod runtime use")), calls.join("\n"));
});

test("the app is not quit while Sparkle holds an update for installation on quit", () => {
    const { status, stdout, calls } = run(["convert", "--execute"], { staged: true });
    assert.equal(status, 1);
    assert.match(stdout, /update staged for installation on quit/);
    assert.ok(!calls.some((c) => c.startsWith("osascript")));
});

test("rollback switches back and keeps the machine's files", () => {
    const dry = run(["rollback"]);
    assert.equal(dry.status, 0);
    assert.deepEqual(mutating(dry.calls), []);
    const { status, calls } = run(["rollback", "--execute"]);
    assert.equal(status, 0);
    assert.deepEqual(mutating(calls), [
        "micropod machine autostart off --force",
        "micropod machine stop",
        "micropod runtime enable apple",
        "micropod runtime use apple",
        "micropod docker uninstall",
        "osascript -e tell application id \"com.skunkworq.micropod\" to quit",
        "open -g /Applications/Micropod.app",
    ]);
    assert.ok(!calls.some((c) => /rm |hvf/.test(c) && !c.startsWith("docker -H")), calls.join("\n"));
});

test("preflight refuses another version and only reads", () => {
    const { status, stdout, calls } = run(["preflight", "--expect-version", "0.14.2"]);
    assert.equal(status, 1);
    assert.match(stdout, /micropod is not 0.14.2/);
    assert.deepEqual(mutating(calls), []);
    assert.ok(calls.includes("micropod setup --dry-run --cpus 12 --memory-mib 32768 --cache-disk-size 64g --no-start"));
});

test("unknown phases and malformed sizes are usage errors", () => {
    assert.equal(run(["teleport"]).status, 2);
    assert.equal(run(["convert", "--os-disk", "128"]).status, 2);
    assert.equal(run(["convert", "--cpus", "0"]).status, 2);
});
