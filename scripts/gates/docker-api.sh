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
#    which must all be kept. Then tc-go's short flow (the reaper, a port wait,
#    the mapped port dialled) in a job container on a job network the
#    machine's socket made, as a Cuttlefish attempt runs: with no settings,
#    with TESTCONTAINERS_HOST_OVERRIDE=localhost, with Ryuk disabled, and two
#    processes of one session (the second reuses the first's reaper). Each
#    receipt line "host" names the address testcontainers-go dialled.
# O  a job's own container through its own socket (owner.sh, in a docker:28-cli
#    job container on that job network, label cuttle.kind=attempt): the
#    io.micropod.owner label, stop/kill/restart/pause/rename/update/rm of
#    itself refused, `docker rm -f $(docker ps -aq)` and the like removing
#    every other container and leaving it running; the family torn down when
#    the machine's socket removes it; and a push to the gate's registry from
#    the job and from the machine's socket: the "digest: sha256:... size: N"
#    line, RepoDigests before and after, manifest and imagetools inspect from
#    the job, a pull by the pushed digest. The registry is a registry:2 the
#    machine's socket publishes on the Mac's loopback (GATE_REGISTRY_PORT),
#    reached from the guest at the host gateway 10.42.0.1 (allowHostPorts),
#    as a registry outside the machine: the machine's own processes
#    (containerd's push, buildkitd) are refused into container networks
#    (docker_host_output_linux.go), so a registry container's own address is
#    never a push target. TLS, with a CA made for the run and trusted by the
#    throwaway's guest and the job container.
# E  the engine's own record of the API errors it answered meanwhile
#    (GET /micropod/metrics: recent_issues, and every route that erred).
#
# Hard checks: every sweep check is pass or a named refusal; noted checks
# (published ports, binds, registries: other pieces of work own them) are
# listed, never failed. --only takes a comma-separated subset of H,F,T,O.
#
# --payload           a payload directory; default: the rig's known-good
#                     payload, cloned (read only)
# --engine-from-tree  build this checkout's guest/runner into the cloned
#                     payload (and copy ci/runner's start.sh and config)
# Environment: GATE_ROOT (/tmp/mpg-dapi, a throwaway directory under /tmp),
# GATE_MICROPOD (.build/debug/micropod), GATE_DISK_FROM
# (~/.micropod/ci/worker.ext4), GATE_DOCKER, GATE_API_PORT (19360),
# GATE_SHIM_PORT (19361), GATE_REGISTRY_PORT (19362: the Mac loopback port of
# the gate's registry), GATE_CACHE_DISK (8g), GATE_IMAGE_NAMES (unset: the
# policy's imageNames is left unset, the shipped default; "family" or
# "shared" sets cache.imageNames, as a rig that turns image names per family
# on does).
#
# Receipt: ~/.micropod/gates/docker-api/<UTC time>/ unless --receipt-dir:
# result.json, host/sweep.tsv, family/sweep.tsv, tc-*.tsv, owner-family.tsv,
# push-host.tsv, engine-errors.json, logs/.
#
# Safety: as scripts/gates/scale.sh — one throwaway machine under GATE_ROOT
# with MICROPOD_LINK_DOCKER_SOCK=0 and its own MICROPOD_API_SOCK, API and
# shim ports, stopped and removed at exit. The rig (~/.micropod/hvf,
# ~/.micropod/docker.sock, ~/.micropod/api.sock, port 45454) is never
# started, stopped, repointed or written. For O, the throwaway's own clone of
# the payload gets a start.sh line that appends the run's registry CA to the
# guest's trust store; the source payload is never changed.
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
ONLY="H,F,T,O"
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
for path in sorted(glob.glob(os.path.join(r, "*", "sweep.tsv")) + glob.glob(os.path.join(r, "*.tsv"))):
    name = os.path.relpath(path, r)
    rows = []
    for line in open(path):
        f = line.rstrip("\n").split("\t")
        if len(f) >= 3 and path.endswith("sweep.tsv"):
            rows.append({"id": f[0], "verdict": f[1], "expect": f[2], "exit": f[3] if len(f) > 3 else "", "message": f[4] if len(f) > 4 else ""})
        elif len(f) >= 2:
            rows.append({"id": f[0], "verdict": {"ok": "pass", "noted": "noted"}.get(f[1], "fail"), "message": f[2] if len(f) > 2 else ""})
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
REG_PORT="${GATE_REGISTRY_PORT:-19362}"
REG_IP=10.42.0.1
REG="$REG_IP:$REG_PORT"
if want O; then
    if lsof -nP -iTCP:"$REG_PORT" -sTCP:LISTEN >/dev/null 2>&1; then abort "the registry's port $REG_PORT is taken on the Mac (GATE_REGISTRY_PORT)"; fi
    # The run's registry CA: trusted by the throwaway's guest (its clone's
    # start.sh, before containerd starts) and by the job container.
    CERTS="$TMPD/certs"
    mkdir -p "$CERTS" && (
        cd "$CERTS" &&
            openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 -subj "/CN=micropod docker-api gate CA $RUN" \
                -addext basicConstraints=critical,CA:TRUE -addext keyUsage=critical,keyCertSign,cRLSign -keyout ca.key -out ca.pem &&
            openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=$REG_IP" -keyout reg.key -out reg.csr &&
            printf 'subjectAltName=IP:%s,IP:127.0.0.1\nbasicConstraints=CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=serverAuth\n' "$REG_IP" >reg.ext &&
            openssl x509 -req -in reg.csr -CA ca.pem -CAkey ca.key -CAcreateserial -days 2 -extfile reg.ext -out reg.pem
    ) >"$R/logs/certs.log" 2>&1 || abort "cannot make the registry's certificates"
    install -m 0644 "$CERTS/ca.pem" "$STAGE/payload/tools/runner/gate-registry-ca.pem" || abort "cannot add the CA to the payload clone"
    python3 - "$STAGE/payload/tools/runner/start.sh" <<'PY2' || abort "cannot add the CA to start.sh"
import sys
p = sys.argv[1]
s = open(p).read()
k = 'step="starting containerd and the engine"\n'
assert k in s, "start.sh has no engine step to hook"
s = s.replace(k, 'if [ -f "$tools/runner/gate-registry-ca.pem" ]; then cat "$tools/runner/gate-registry-ca.pem" >>/etc/ssl/certs/ca-certificates.crt || true; fi\n' + k, 1)
open(p, "w").write(s)
PY2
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
python3 - "$MROOT/machine.json" "${GATE_IMAGE_NAMES:-}" "$(want O && echo "$REG_PORT")" <<'PY' || abort "cannot set the disk flush mode"
import json, sys
config = json.load(open(sys.argv[1]))
config["osDiskFlush"] = "fsync"
if sys.argv[2]:
    config.setdefault("cache", {})["imageNames"] = sys.argv[2]
if sys.argv[3]:
    # The gate's registry, on the Mac's loopback, at the host gateway.
    config["allowHostPorts"] = sorted(set(config.get("allowHostPorts", []) + [int(sys.argv[3])]))
json.dump(config, open(sys.argv[1], "w"), indent=2)
PY
"$M" machine cache policy --default-trust untrusted --docker-socket any --default-limits none >"$R/logs/policy.log" 2>&1 || { cat "$R/logs/policy.log"; abort "the policy was refused"; }
"$M" machine start --timeout 300 >"$R/logs/machine-start.log" 2>&1 || { tail -20 "$R/logs/machine-start.log"; abort "machine start failed"; }
for _ in $(seq 1 240); do curl -s -m 2 --unix-socket "$SOCK" http://d/_ping 2>/dev/null | grep -q OK && break; sleep 0.5; done
curl -s -m 5 --unix-socket "$SOCK" http://d/version >"$R/logs/version.json" || abort "the engine never answered"
cp "$MROOT/run/guest-config/cache-policy.json" "$R/logs/cache-policy.json" 2>/dev/null
log "engine $(python3 -c "import json,sys; print(json.load(open(sys.argv[1])).get('GitCommit'))" "$R/logs/version.json")"
pull_pids=()
for image in alpine:3.20 busybox:1.36 redis:7-alpine nginx:alpine registry:2 docker:28-cli node:22-alpine testcontainers/ryuk:0.11.0; do
    "$DOCKER" pull -q "$image" >>"$R/logs/pull.log" 2>&1 &
    pull_pids+=("$!")
    if [ "${#pull_pids[@]}" -ge 4 ]; then
        wait "${pull_pids[0]}" || abort "cannot pull images (see $R/logs/pull.log)"
        pull_pids=("${pull_pids[@]:1}")
    fi
done
for pid in "${pull_pids[@]}"; do
    wait "$pid" || abort "cannot pull images (see $R/logs/pull.log)"
done
curl -s -m 10 --unix-socket "$SOCK" http://d/micropod/metrics >"$R/logs/metrics-before.json"

# A job network the machine's socket makes, as Cuttlefish makes one for its
# attempts (their default route is its gateway), and the gate's registry.
JOBNET="dapi-jobnet-$RUN"
if want T || want O; then
    "$DOCKER" network create --subnet 10.91.250.0/24 "$JOBNET" >"$R/logs/jobnet.log" 2>&1 || abort "cannot create the job network: $(tail -1 "$R/logs/jobnet.log")"
fi
if want O; then
    "$DOCKER" create --name "dapi-reg-$RUN" -p "127.0.0.1:$REG_PORT:5000" -e REGISTRY_HTTP_ADDR=0.0.0.0:5000 \
        -e REGISTRY_HTTP_TLS_CERTIFICATE=/certs/reg.pem -e REGISTRY_HTTP_TLS_KEY=/certs/reg.key registry:2 >"$R/logs/registry.log" 2>&1 &&
        "$DOCKER" cp "$CERTS" "dapi-reg-$RUN:/certs" >>"$R/logs/registry.log" 2>&1 &&
        "$DOCKER" start "dapi-reg-$RUN" >>"$R/logs/registry.log" 2>&1 || abort "the registry did not start: $(tail -1 "$R/logs/registry.log")"
    for _ in $(seq 1 40); do curl -s -m 2 --cacert "$CERTS/ca.pem" "https://127.0.0.1:$REG_PORT/v2/" >/dev/null 2>&1 && break; sleep 0.25; done
    curl -s -m 2 --cacert "$CERTS/ca.pem" "https://127.0.0.1:$REG_PORT/v2/" >/dev/null 2>&1 || abort "the registry does not answer on the Mac's 127.0.0.1:$REG_PORT"
fi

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
    # A job container on a job network: what a workflow's tests see.
    tc_job() { # NAME ENV... : tc-go's short flow in a job container on the job network
        name=$1
        shift
        envs=""
        for e in "$@"; do envs="$envs -e $e"; done
        # shellcheck disable=SC2086
        "$DOCKER" run --rm --name "dapi-tc-$name-$RUN" --network "$JOBNET" --label cuttle.kind=attempt $envs -e TC_FLOWS=short \
            -v /var/run/docker.sock:/var/run/docker.sock "dapi-tc-go:$RUN" >"$R/tc-go-$name.tsv" 2>"$R/logs/tc-go-$name.err"
        log "T: tc-go $name exit $? (host $(awk -F'\t' '$1 == "host" {print $3}' "$R/tc-go-$name.tsv"))"
    }
    log "T: testcontainers-go in a job container on a job network"
    tc_job jobnet
    tc_job jobnet-override TESTCONTAINERS_HOST_OVERRIDE=localhost
    tc_job jobnet-noryuk TESTCONTAINERS_RYUK_DISABLED=true
    # Two processes of one session (one parent): the second finds the first's
    # reaper and waits for it ("reaper: from container ...").
    "$DOCKER" run --rm --name "dapi-tc-reuse-$RUN" --network "$JOBNET" --label cuttle.kind=attempt -e TC_FLOWS=short --entrypoint sh \
        -v /var/run/docker.sock:/var/run/docker.sock "dapi-tc-go:$RUN" -c 'TC_HOLD=20s /tc-go >/tmp/a.tsv 2>/tmp/a.err & a=$!; sleep 4; /tc-go >/tmp/b.tsv 2>/tmp/b.err; rb=$?; wait $a; ra=$?; sed "s/^/first./" /tmp/a.tsv; sed "s/^/second./" /tmp/b.tsv; cat /tmp/a.err /tmp/b.err >&2; [ "$ra$rb" = 00 ]' \
        >"$R/tc-go-jobnet-reuse.tsv" 2>"$R/logs/tc-go-jobnet-reuse.err"
    log "T: tc-go jobnet-reuse exit $?; $(grep -c 'from container\|obtained from Docker' "$R/logs/tc-go-jobnet-reuse.err") reuse lines"
    "$DOCKER" image rm -f "dapi-tc-go:$RUN" >/dev/null 2>&1
fi

# O: a job's own container through its own socket, and the digest it pins.
if want O; then
    OWN="dapi-owner-$RUN"
    log "O: the job's own container on its own socket, and a push"
    "$DOCKER" run -d --name "$OWN" --network "$JOBNET" --label cuttle.kind=attempt -v /var/run/docker.sock:/var/run/docker.sock docker:28-cli sleep 7200 >"$R/logs/owner-start.log" 2>&1 ||
        abort "the job container did not start: $(tail -1 "$R/logs/owner-start.log")"
    "$DOCKER" cp "$GATE/owner.sh" "$OWN:/owner.sh" >/dev/null && "$DOCKER" cp "$CERTS/ca.pem" "$OWN:/tmp/gate-ca.pem" >/dev/null || abort "cannot copy into $OWN"
    "$DOCKER" exec "$OWN" sh -c "cat /tmp/gate-ca.pem >>/etc/ssl/certs/ca-certificates.crt && mkdir -p '/etc/docker/certs.d/$REG' && cp /tmp/gate-ca.pem '/etc/docker/certs.d/$REG/ca.crt'" >/dev/null 2>&1
    "$DOCKER" exec "$OWN" sh /owner.sh "$REG" >"$R/owner-family.tsv" 2>"$R/logs/owner-family.err"
    log "O: owner.sh exit $?"
    # The machine's socket still removes the job's container, and with it
    # what the job created.
    child="$("$DOCKER" exec "$OWN" docker run -d alpine:3.20 sleep 600 2>/dev/null)"
    running="$("$DOCKER" inspect -f '{{.State.Running}}' "$OWN" 2>&1)"
    if [ "$running" = true ]; then printf 'owner.survived\tok\tthe job container ran through owner.sh\n' >>"$R/owner-family.tsv"
    else printf 'owner.survived\tfail\tthe job container: %s\n' "$running" >>"$R/owner-family.tsv"; fi
    "$DOCKER" rm -f "$OWN" >"$R/logs/owner-rm.log" 2>&1
    rc=$?
    gone=""
    for _ in $(seq 1 120); do
        [ -z "$("$DOCKER" ps -aq --no-trunc --filter "id=$child")" ] && gone=1 && break
        sleep 0.5
    done
    if [ "$rc" = 0 ] && [ -n "$child" ] && [ -n "$gone" ]; then printf 'owner.teardown\tok\tthe machine'"'"'s rm -f of the job container removed its child %.12s\n' "$child" >>"$R/owner-family.tsv"
    else printf 'owner.teardown\tfail\trm -f exit %s, child %.12s gone %s: %s\n' "$rc" "$child" "${gone:-no}" "$(tail -1 "$R/logs/owner-rm.log")" >>"$R/owner-family.tsv"; fi
    # The same push from the machine's socket (the Mac's CLI).
    log "O: a push from the machine's socket"
    HC="$TMPD/push-host"
    mkdir -p "$HC" && printf 'FROM alpine:3.20\nRUN echo host-%s >/stamp\n' "$RUN" >"$HC/Dockerfile"
    himg="$REG/gate/host-$RUN:1"
    {
        if "$DOCKER" build -q -t "$himg" "$HC" >"$R/logs/push-host-build.log" 2>&1; then
            hbefore="$("$DOCKER" inspect --format '{{json .RepoDigests}}' "$himg" 2>&1)"
            "$DOCKER" push "$himg" >"$R/logs/push-host.log" 2>&1
            rc=$?
            hdig="$(sed -n 's/.*: digest: \(sha256:[0-9a-f]\{64\}\) size: [0-9][0-9]*.*/\1/p' "$R/logs/push-host.log" | tail -1)"
            if [ "$rc" = 0 ] && [ -n "$hdig" ]; then printf 'push.digest-line\tok\t%s\n' "$(grep -m1 'digest: sha256' "$R/logs/push-host.log")"
            else printf 'push.digest-line\tfail\texit %s: %s\n' "$rc" "$(tail -1 "$R/logs/push-host.log")"; fi
            hpin="$("$DOCKER" inspect --format '{{index .RepoDigests 0}}' "$himg" 2>&1)"
            if [ -n "$hdig" ] && [ "$hpin" = "$REG/gate/host-$RUN@$hdig" ]; then printf 'push.repodigests\tok\t%s (before the push: %s)\n' "$hpin" "$hbefore"
            else printf 'push.repodigests\tfail\tgot %s (all %s, before %s), want %s\n' "$hpin" "$("$DOCKER" inspect --format '{{json .RepoDigests}}' "$himg" 2>&1)" "$hbefore" "$REG/gate/host-$RUN@$hdig"; fi
            "$DOCKER" image rm -f "$himg" >/dev/null 2>&1
        else
            printf 'push.build\tfail\t%s\n' "$(tail -1 "$R/logs/push-host-build.log")"
        fi
    } >"$R/push-host.tsv"
fi
if want T || want O; then
    "$DOCKER" rm -f "dapi-reg-$RUN" >/dev/null 2>&1
    "$DOCKER" network rm "$JOBNET" >/dev/null 2>&1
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
