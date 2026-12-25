import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

function probe(t, { version = "0.0.12345", formatter = true, complete = true } = {}) {
    const home = mkdtempSync(join(tmpdir(), "rig go "));
    t.after(() => rmSync(home, { recursive: true, force: true }));
    const bin = join(home, "bin");
    mkdirSync(bin);
    writeFileSync(join(bin, "go"), `#!/bin/sh
[ "$GOTOOLCHAIN" = local ] || exit 1
case "$*" in
    "env GOVERSION") echo go${version} ;;
    "env GOROOT") echo "$HOME" ;;
    "list -deps std") [ "$GOPROXY" = off ] && ${complete} ;;
    *) exit 1 ;;
esac
`, { mode: 0o755 });
    if (formatter) writeFileSync(join(bin, "gofmt"), "#!/bin/sh\n", { mode: 0o755 });
    const env = { HOME: home, PATH: bin + ":/bin:/usr/bin" };
    for (const key of ["GITHUB_PATH", "GITHUB_ENV", "GITHUB_OUTPUT"]) {
        env[key] = join(home, key);
        writeFileSync(env[key], "");
    }
    execFileSync("bash", ["scripts/ci_rig_go.sh", "0.0.12345"], { env });
    const read = key => readFileSync(env[key], "utf8");
    return { bin, path: read("GITHUB_PATH"), env: read("GITHUB_ENV"), output: read("GITHUB_OUTPUT") };
}

test("an exact local toolchain provides both go and gofmt", t => {
    const result = probe(t);
    assert.equal(result.path, result.bin + "\n");
    assert.equal(result.env, "GOTOOLCHAIN=local\n");
    assert.equal(result.output, "found=true\n");
});

test("a mismatched or incomplete toolchain leaves setup-go a clean environment", t => {
    for (const bad of [{ version: "0.0.12344" }, { formatter: false }, { complete: false }]) {
        const result = probe(t, bad);
        assert.equal(result.output, "found=false\n");
        assert.equal(result.path, "");
        assert.equal(result.env, "");
    }
});
