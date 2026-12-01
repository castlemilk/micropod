#!/bin/bash
# scripts/gates/docker-api.sh — the Docker API CI jobs use, on a throwaway
# hvf machine, through the machine's socket and through a family socket:
# every answer the engine gives that dockerd would not, with a receipt.
#
#   scripts/gates/docker-api.sh [--payload DIR] [--engine-from-tree]
#                               [--cpus N] [--memory-mib N] [--only LIST]
#                               [--receipt-dir DIR] [--keep] [--help]
#
# The machine runs as a shared-engine rig does: default trust untrusted,
# `dockerSocket: any`, `defaultLimits: none`, OS disk flush fsync.
#
# H  the sweep (scripts/gates/docker-api/sweep.sh) with the Mac's docker CLI
#    and compose on the machine's own socket, as a macOS runner's steps use
#    it; its compose project lives in the machine's workspace share.
# F  the same sweep inside a docker:28-cli container given a family socket
#    (-v /var/run/docker.sock), as a Linux runner's job container uses it.
# T  testcontainers-go (scripts/gates/docker-api/tc-go, built for the Mac and
#    for linux/arm64) on the machine's socket and on a family socket, and
#    testcontainers-node (tc-node, installed from npm in node:22-alpine) on
#    a family socket: Ryuk, wait strategies, mapped ports, a logs consumer,
#    files copied in and out; and tc-go's raw create bodies that name volumes
#    (this job's, one through a path, another job's) as their anonymous ones,
#    which must all be kept.
# E  the engine's own record of the API errors it answered meanwhile
#    (GET /micropod/metrics: recent_issues, and every route that erred).
#
# Hard checks: every sweep check is pass or a named refusal; noted checks
# (published ports, binds, registries: other pieces of work own them) are
# listed, never failed. --only takes a comma-separated subset of H,F,T.
#
# --payload           a payload directory; default: the rig's known-good
#                     payload, cloned (read only)
# --engine-from-tree  build this checkout's guest/runner into the cloned
#                     payload (and copy ci/runner's start.sh and config)
# Environment: GATE_ROOT (/tmp/mpg-dapi, a throwaway directory under /tmp),
# GATE_MICROPOD (.build/debug/micropod), GATE_DISK_FROM
# (~/.micropod/ci/worker.ext4), GATE_DOCKER, GATE_API_PORT (19360),
# GATE_SHIM_PORT (19361), GATE_CACHE_DISK (8g), GATE_IMAGE_NAMES (unset: the
# policy's imageNames is left unset, the shipped default; "family" or
# "shared" sets cache.imageNames, as a rig that turns image names per family
# on does).
#
# Receipt: ~/.micropod/gates/docker-api/<UTC time>/ unless --receipt-dir:
# result.json, host/sweep.tsv, family/sweep.tsv, tc-*.tsv, engine-errors.json,
# logs/.
#
# Safety: as scripts/gates/scale.sh — one throwaway machine under GATE_ROOT
# with MICROPOD_LINK_DOCKER_SOCK=0 and its own MICROPOD_API_SOCK, API and
# shim ports, stopped and removed at exit. The rig (~/.micropod/hvf,
# ~/.micropod/docker.sock, ~/.micropod/api.sock, port 45454) is never
# started, stopped, repointed or written.
#
# Exit status: 0 nothing failed, 1 a check failed, 2 the gate could not run.
set -o pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
GATE="$HERE/docker-api"
REPO="$(cd "$HERE/../.." && pwd)"
PAYLOAD_SRC=""
FROM_TREE=0
CPUS=6
MEM=12288
ONLY="H,F,T"
KEEP=0
TS="$(date -u +%Y%m%dT%H%M%SZ)"
R="$HOME/.micropod/gates/docker-api/$TS"

usage() { sed -n '2,/^set -o pipefail/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//'; }
while [ "$#" -gt 0 ]; do
    case $1 in
    --payload) PAYLOAD_SRC=$2 && shift ;;
    --engine-from-tree) FROM_TREE=1 ;;
    --cpus) CPUS=$2 && shift ;;
    --memory-mib) MEM=$2 && shift ;;
    --only) ONLY=$2 && shift ;;
    --receipt-dir) R=$2 && shift ;;
    --keep) KEEP=1 ;;
    -h | --help) usage && exit 0 ;;
    *) echo "unknown argument $1 (see --help)" >&2 && exit 2 ;;
    esac
    shift
done
case "$CPUS$MEM" in *[!0-9]*) echo "--cpus and --memory-mib must be numbers" >&2 && exit 2 ;; esac
case "${GATE_IMAGE_NAMES:-}" in "" | family | shared) ;; *) echo "GATE_IMAGE_NAMES must be family or shared" >&2 && exit 2 ;; esac
want() { case ",$ONLY," in *",$1,"*) return 0 ;; esac; return 1; }

BASE="${GATE_ROOT:-/tmp/mpg-dapi}"
case "$BASE" in
*/ | *//* | */./* | */. | */../* | */..) echo "GATE_ROOT must be a plain directory under /tmp" >&2 && exit 2 ;;
/tmp/?* | /private/tmp/?*) ;;
*) echo "GATE_ROOT must be a throwaway directory under /tmp (got '$BASE')" >&2 && exit 2 ;;
esac
MARKER=.micropod-gate-docker-api
if [ -e "$BASE" ] && [ ! -f "$BASE/$MARKER" ] && [ -n "$(ls -A "$BASE" 2>/dev/null)" ]; then
    echo "$BASE exists and was not made by this harness (no $MARKER)" >&2
    exit 2
fi
MROOT="$BASE/m"
WS="$BASE/ws"
STAGE="$BASE/stage"
TMPD="$BASE/tmp"
SOCK="$MROOT/run/docker.sock"
M="${GATE_MICROPOD:-$REPO/.build/debug/micropod}"
DISK_FROM="${GATE_DISK_FROM:-$HOME/.micropod/ci/worker.ext4}"
if [ -n "${GATE_DOCKER:-}" ]; then DOCKER=$GATE_DOCKER; elif [ -x /opt/homebrew/bin/docker ]; then DOCKER=/opt/homebrew/bin/docker; else DOCKER="$(command -v docker)"; fi
RUN="da$(date +%s)"

if [ -z "$PAYLOAD_SRC" ]; then
    KG="$HOME/.micropod/hvf/known-good"
    [ -L "$KG" ] && PAYLOAD_SRC="$HOME/.micropod/hvf/$(readlink "$KG")"
fi
for need in "$M" "$DOCKER"; do [ -x "$need" ] || { echo "missing executable $need" >&2 && exit 2; }; done
for need in micropod-vmm Image mp-hvf-init.cpio tools/runner/start.sh; do
    [ -f "$PAYLOAD_SRC/$need" ] || { echo "payload '$PAYLOAD_SRC' lacks $need (pass --payload)" >&2 && exit 2; }
done
[ -f "$DISK_FROM" ] || { echo "missing OS disk image $DISK_FROM" >&2 && exit 2; }

mkdir -p "$R/logs" "$R/host" "$R/family" || exit 2
R="$(cd "$R" && pwd)"
exec > >(tee -a "$R/logs/harness.log") 2>&1
log() { printf '%s docker-api: %s\n' "$(date +%H:%M:%S)" "$*"; }

export MICROPOD_HVF_ROOT="$MROOT"
export MICROPOD_RUNTIMES_CONFIG="$TMPD/runtimes.json"
export MICROPOD_CLI="$M"
export MICROPOD_DOCKER_SOCK="$MROOT/canonical-docker.sock"
export MICROPOD_LINK_DOCKER_SOCK=0
export MICROPOD_API_SOCK="$BASE/api.sock"
export MICROPOD_API_PORT="${GATE_API_PORT:-19360}"
export MICROPOD_SHIM_TCP_PORT="${GATE_SHIM_PORT:-19361}"
export MICROPOD_CI_HOME="$BASE/ci"
export MICROPOD_HVF_AUTOSTART=0
export MICROPOD_NO_UPDATE_NOTIFIER=1
export PYTHONDONTWRITEBYTECODE=1
unset MICROPOD_DEFAULT_RUNTIME DOCKER_CONTEXT BUILDX_BUILDER DOCKER_BUILDKIT
export DOCKER_HOST="unix://$SOCK"
export DOCKER_CONFIG="$TMPD/docker"
RIG_LINK_BEFORE="$(readlink "$HOME/.micropod/docker.sock" 2>/dev/null || echo absent)"

remove_tree() { [ ! -e "$1" ] || { chmod -R u+w "$1" 2>/dev/null; rm -rf "$1"; }; }
ABORTED=""
write_result() {
    python3 -I - "$R" "$TS" "$BASE" "$ABORTED" "$CPUS" "$MEM" "${GATE_IMAGE_NAMES:-}" <<'PY'
import datetime, glob, json, os, sys
r, ts, base, aborted, cpus, mem, image_names = sys.argv[1:]
sections = {}
for path in sorted(glob.glob(os.path.join(r, "*", "sweep.tsv")) + glob.glob(os.path.join(r, "tc-*.tsv"))):
    name = os.path.relpath(path, r)
    rows = []
    for line in open(path):
        f = line.rstrip("\n").split("\t")
        if len(f) >= 3 and path.endswith("sweep.tsv"):
            rows.append({"id": f[0], "verdict": f[1], "expect": f[2], "exit": f[3] if len(f) > 3 else "", "message": f[4] if len(f) > 4 else ""})
        elif len(f) >= 2:
            rows.append({"id": f[0], "verdict": "pass" if f[1] == "ok" else "fail", "message": f[2] if len(f) > 2 else ""})
    sections[name] = rows
summary = {k: {v: sum(1 for x in rows if x["verdict"] == v) for v in ("pass", "fail", "refused", "noted")} for k, rows in sections.items()}
bad = [k + " " + x["id"] for k, rows in sections.items() for x in rows if x["verdict"] == "fail"]
verdict = "error" if aborted else ("fail" if bad or not sections else "pass")
json.dump({"gate": "docker-api: the Docker API CI jobs use, on the machine's socket and a family socket",
           "receipt": r, "started": datetime.datetime.strptime(ts, "%Y%m%dT%H%M%SZ").replace(tzinfo=datetime.timezone.utc).isoformat(),
           "finished": datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="seconds"),
           "machine": {"cpus": int(cpus), "memoryMiB": int(mem), "imageNames": image_names or None}, "throwawayRoot": base, "aborted": aborted or None,
           "verdict": verdict, "summary": summary, "failed": bad, "sections": sections},
          open(os.path.join(r, "result.json"), "w"), indent=2)
print("result: %s" % verdict + (" (aborted: %s)" % aborted if aborted else ""))
for k, s in summary.items():
    print("  %-22s %3d pass %3d fail %3d refused %3d noted" % (k, s["pass"], s["fail"], s["refused"], s["noted"]))
for b in bad:
    print("  failed:", b)
PY
}
cleanup() {
    local rc=$?
    set +e
    [ -n "$ABORTED" ] || [ "$rc" -le 1 ] || ABORTED="interrupted (exit $rc)"
    if [ -f "$MROOT/machine.json" ]; then
        curl -s -m 10 --unix-socket "$SOCK" http://d/micropod/metrics >"$R/logs/metrics-final.json" 2>/dev/null
        "$M" machine logs -n 400 >"$R/logs/console-tail.log" 2>&1
        [ -f "$MROOT/logs/supervisor.log" ] && tail -c 1000000 "$MROOT/logs/supervisor.log" >"$R/logs/supervisor.log"
        "$M" machine stop >"$R/logs/final-stop.log" 2>&1
    fi
    write_result
    log "rig link ~/.micropod/docker.sock -> $(readlink "$HOME/.micropod/docker.sock" 2>/dev/null || echo absent) (before: $RIG_LINK_BEFORE)"
    if [ "$KEEP" != 1 ] && [ -f "$BASE/$MARKER" ]; then remove_tree "$BASE"; fi
    log "receipt: $R/result.json"
    if [ -n "$ABORTED" ]; then exit 2; fi
    if python3 -c "import json,sys; sys.exit(0 if json.load(open(sys.argv[1]))['verdict'] == 'pass' else 1)" "$R/result.json"; then exit 0; fi
    exit 1
}
trap cleanup EXIT
trap 'exit 130' INT TERM
abort() { ABORTED=$1 && log "ABORT: $1" && exit 2; }

log "receipt $R"
log "throwaway root $BASE; $CPUS CPUs, $MEM MiB; payload $PAYLOAD_SRC; sections $ONLY; imageNames ${GATE_IMAGE_NAMES:-unset}"
"$M" machine stop >/dev/null 2>&1
remove_tree "$BASE"
{ mkdir -p "$BASE" "$MROOT" "$WS" "$STAGE" "$TMPD/docker" && touch "$BASE/$MARKER"; } || abort "cannot create $BASE"
python3 -c 'import json,os,sys; json.dump({"cliPluginsExtraDirs": [os.path.expanduser("~/.docker/cli-plugins")]}, open(sys.argv[1], "w"))' "$DOCKER_CONFIG/config.json"
cp -cR "$PAYLOAD_SRC/." "$STAGE/payload/" 2>/dev/null || cp -R "$PAYLOAD_SRC/." "$STAGE/payload/"
chmod -R u+w "$STAGE/payload"
if [ "$FROM_TREE" == 1 ]; then
    runner="$STAGE/payload/tools/runner"
    install -m 0644 "$REPO"/ci/runner/*.toml "$REPO"/ci/runner/*.conflist "$runner/" || abort "cannot copy ci/runner's configuration"
    install -m 0755 "$REPO/ci/runner/start.sh" "$REPO/ci/runner/published-ports.sh" "$REPO/ci/runner/rootless.sh" "$runner/" || abort "cannot copy ci/runner's scripts"
    install -m 0755 "$REPO/ci/runner/micropod-bridge" "$runner/cni/" || abort "cannot copy ci/runner's CNI plugin"
    (cd "$REPO/guest/runner" && env -u GOROOT GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath \
        -ldflags "-X main.engineCommit=$(git -C "$REPO" rev-parse HEAD)" -o "$runner/bin/job" .) >"$R/logs/engine-build.log" 2>&1 ||
        { tail -20 "$R/logs/engine-build.log"; abort "the engine did not build"; }
fi
if want T; then
    mkdir -p "$TMPD/tc-image"
    (cd "$GATE/tc-go" && env -u GOROOT GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -o "$TMPD/tc-image/tc-go" . &&
        env -u GOROOT CGO_ENABLED=0 go build -trimpath -o "$TMPD/tc-go-host" .) >"$R/logs/tc-go-build.log" 2>&1 ||
        { tail -20 "$R/logs/tc-go-build.log"; abort "tc-go did not build"; }
fi
"$M" machine install --vmm "$STAGE/payload/micropod-vmm" --kernel "$STAGE/payload/Image" --initrd "$STAGE/payload/mp-hvf-init.cpio" \
    --tools "$STAGE/payload/tools" --disk-from "$DISK_FROM" --cache-disk-size "${GATE_CACHE_DISK:-8g}" --cpus "$CPUS" --memory-mib "$MEM" --workspace "$WS" >"$R/logs/install.log" 2>&1 ||
    { cat "$R/logs/install.log"; abort "machine install failed"; }
python3 - "$MROOT/machine.json" "${GATE_IMAGE_NAMES:-}" <<'PY' || abort "cannot set the disk flush mode"
import json, sys
config = json.load(open(sys.argv[1]))
config["osDiskFlush"] = "fsync"
if sys.argv[2]:
    config.setdefault("cache", {})["imageNames"] = sys.argv[2]
json.dump(config, open(sys.argv[1], "w"), indent=2)
PY
"$M" machine cache policy --default-trust untrusted --docker-socket any --default-limits none >"$R/logs/policy.log" 2>&1 || { cat "$R/logs/policy.log"; abort "the policy was refused"; }
"$M" machine start --timeout 300 >"$R/logs/machine-start.log" 2>&1 || { tail -20 "$R/logs/machine-start.log"; abort "machine start failed"; }
for _ in $(seq 1 240); do curl -s -m 2 --unix-socket "$SOCK" http://d/_ping 2>/dev/null | grep -q OK && break; sleep 0.5; done
curl -s -m 5 --unix-socket "$SOCK" http://d/version >"$R/logs/version.json" || abort "the engine never answered"
cp "$MROOT/run/guest-config/cache-policy.json" "$R/logs/cache-policy.json" 2>/dev/null
log "engine $(python3 -c "import json,sys; print(json.load(open(sys.argv[1])).get('GitCommit'))" "$R/logs/version.json")"
for image in alpine:3.20 busybox:1.36 redis:7-alpine nginx:alpine registry:2 docker:28-cli node:22-alpine testcontainers/ryuk:0.11.0; do
    "$DOCKER" pull -q "$image" >>"$R/logs/pull.log" 2>&1 || abort "cannot pull $image"
done
curl -s -m 10 --unix-socket "$SOCK" http://d/micropod/metrics >"$R/logs/metrics-before.json"

# H: the machine's own socket, from the Mac.
if want H; then
    log "H: the sweep on the machine's socket"
    mkdir -p "$WS/host-sweep"
    SWEEP_WORKDIR="$(cd "$WS/host-sweep" && pwd -P)" SWEEP_DOCKER="$DOCKER" sh "$GATE/sweep.sh" "$R/host" host >"$R/logs/sweep-host.log" 2>&1
    log "H: $(tail -1 "$R/logs/sweep-host.log")"
fi

# F: a family socket, inside a container that binds docker.sock.
if want F; then
    log "F: the sweep on a family socket"
    FAM="dapi-family-$RUN"
    "$DOCKER" run -d --name "$FAM" -v /var/run/docker.sock:/var/run/docker.sock docker:28-cli sleep 7200 >"$R/logs/family-start.log" 2>&1 ||
        abort "the family container did not start: $(tail -1 "$R/logs/family-start.log")"
    "$DOCKER" cp "$GATE/sweep.sh" "$FAM:/sweep.sh" >/dev/null || abort "cannot copy the sweep into $FAM"
    "$DOCKER" exec "$FAM" sh /sweep.sh /out family >"$R/logs/sweep-family.log" 2>&1
    log "F: $(tail -1 "$R/logs/sweep-family.log")"
    "$DOCKER" cp "$FAM:/out/sweep.tsv" "$R/family/sweep.tsv" >/dev/null 2>&1 || log "F: no results came back"
    "$DOCKER" exec "$FAM" sh -c 'cd /tmp && tar -cf - tmp.*/logs 2>/dev/null' >"$R/logs/family-check-logs.tar" 2>/dev/null
    "$DOCKER" rm -f "$FAM" >/dev/null 2>&1
fi

# T: testcontainers-go and testcontainers-node.
if want T; then
    log "T: testcontainers-go on the machine's socket"
    TESTCONTAINERS_RYUK_CONNECTION_TIMEOUT=60s "$TMPD/tc-go-host" >"$R/tc-go-host.tsv" 2>"$R/logs/tc-go-host.err"
    log "T: tc-go host exit $?"
    printf 'FROM alpine:3.20\nCOPY tc-go /tc-go\nENTRYPOINT ["/tc-go"]\n' >"$TMPD/tc-image/Dockerfile"
    "$DOCKER" build -q -t "dapi-tc-go:$RUN" "$TMPD/tc-image" >"$R/logs/tc-go-image.log" 2>&1
    log "T: testcontainers-go on a family socket"
    # Another job's volume (the machine socket's), which tc-go's create
    # bodies name as their anonymous volumes (engine_fields.go): it must keep
    # its file.
    FOREIGN="dapi-foreign-$RUN"
    "$DOCKER" run --rm -v "$FOREIGN:/v" alpine:3.20 sh -c 'echo kept >/v/f' >"$R/logs/foreign-volume.log" 2>&1
    "$DOCKER" run --rm --name "dapi-tc-go-$RUN" -e TC_FOREIGN_VOLUME="$FOREIGN" -v /var/run/docker.sock:/var/run/docker.sock "dapi-tc-go:$RUN" >"$R/tc-go-family.tsv" 2>"$R/logs/tc-go-family.err"
    log "T: tc-go family exit $?"
    kept="$("$DOCKER" run --rm -v "$FOREIGN:/v" alpine:3.20 cat /v/f 2>&1 | tr -d '\r' | head -1)"
    if [ "$kept" = kept ]; then printf 'engine-fields.foreign-volume\tok\tanother job'"'"'s volume kept its file\n' >>"$R/tc-go-family.tsv"
    else printf 'engine-fields.foreign-volume\tfail\tanother job'"'"'s volume lost its file: %s\n' "$kept" >>"$R/tc-go-family.tsv"; fi
    "$DOCKER" volume rm -f "$FOREIGN" >/dev/null 2>&1
    log "T: testcontainers-node on a family socket"
    NODE="dapi-tc-node-$RUN"
    "$DOCKER" run -d --name "$NODE" -w /flows -v /var/run/docker.sock:/var/run/docker.sock node:22-alpine sleep 3600 >/dev/null 2>&1
    "$DOCKER" exec "$NODE" mkdir -p /flows >/dev/null 2>&1
    "$DOCKER" cp "$GATE/tc-node/flows.mjs" "$NODE:/flows/flows.mjs" >/dev/null 2>&1
    "$DOCKER" cp "$GATE/tc-node/package.json" "$NODE:/flows/package.json" >/dev/null 2>&1
    "$DOCKER" exec "$NODE" npm install --no-audit --no-fund --loglevel=error >"$R/logs/tc-node-install.log" 2>&1 || log "T: npm install failed: $(tail -2 "$R/logs/tc-node-install.log")"
    "$DOCKER" exec "$NODE" node flows.mjs >"$R/tc-node-family.tsv" 2>"$R/logs/tc-node-family.err"
    log "T: tc-node family exit $?"
    "$DOCKER" rm -f "$NODE" >/dev/null 2>&1
    "$DOCKER" image rm -f "dapi-tc-go:$RUN" >/dev/null 2>&1
fi

# E: what the engine itself recorded.
curl -s -m 10 --unix-socket "$SOCK" http://d/micropod/metrics >"$R/logs/metrics-after.json"
python3 -I - "$R/logs/metrics-after.json" "$R/engine-errors.json" <<'PY'
import json, sys
m = json.load(open(sys.argv[1]))
api = m.get("api", {})
routes = {k: v for k, v in (api.get("routes") or {}).items() if isinstance(v, dict) and v.get("errors")}
json.dump({"routes_with_errors": routes, "recent_issues": m.get("recent_issues")}, open(sys.argv[2], "w"), indent=2)
print("E: %d routes answered an error" % len(routes))
PY
