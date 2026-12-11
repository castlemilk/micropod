#!/bin/bash
# scripts/gates/nested.sh — privileged containers on a throwaway hvf machine:
# kind and docker-in-docker through the machine's socket and through a
# trusted job's own socket, under each `cache.privilegedContainers` setting,
# with a receipt.
#
#   scripts/gates/nested.sh [--payload DIR] [--engine-from-tree]
#                           [--cpus N] [--memory-mib N] [--only LIST]
#                           [--receipt-dir DIR] [--keep] [--help]
#
# The machine runs as a shared-engine rig does: default trust untrusted,
# `dockerSocket: any`, `defaultLimits: none`, OS disk flush fsync. Sections
# (--only takes a comma-separated subset; U, H and T need J, C needs T):
#
# U  unset policy: --privileged, --cap-add, --device, --security-opt and
#    exec --privileged refused by name with how the owner allows them, on
#    the machine's socket and a trusted job's; no socket reports
#    privileged-containers; kind's IPv6 network create answered with the
#    error kind falls back on, its IPv4 create taken, inspect EnableIPv6
#    false; kind create cluster fails on the refusal.
# H  `--privileged host`: the machine's socket reports the capability and a
#    trusted job's does not (its privileged run refused); exec --privileged
#    gets every capability; kind v0.32 from the Mac on the machine's socket
#    (API server on 127.0.0.1:GATE_KIND_PORT): create, node Ready, a pod
#    Running, Service DNS from another pod, kubectl from the Mac, an image
#    built on the machine kind-loaded and run with imagePullPolicy Never, kind
#    delete leaving nothing; the machine back to its baseline after.
# J  the job image: docker:28-cli with curl, kind and kubectl (linux/arm64,
#    checked against their published sha256), built on the machine's socket.
# T  `--privileged trusted`: an untrusted job's privileged run refused; in a
#    trusted job (io.micropod.cache.trust=trusted, -v docker.sock) its socket
#    reports the capability, a buildx --load build, kind with two nodes
#    (create, checks with that image kind-loaded, delete), docker:dind (D),
#    a one-node cluster left running, and an untrusted job beside it (P).
# D  docker:dind in the trusted job as GitLab runs it: a privileged sibling
#    on the job's network, TLS on 2376, a nested run, build and published
#    port reached from the job at NAME:8080.
# P  an untrusted job while the trusted one's cluster and daemon run: its
#    own containers run, it sees and reaches none of the trusted job's, and
#    its socket refuses --privileged.
# C  the trusted job removed through the machine's socket: its family (the
#    kind nodes, dind, their networks and volumes) gone, the machine's
#    processes, mounts, cgroups, network namespaces and kernel settings back
#    to the baseline taken before the first privileged container.
#
# The kernel settings privileged containers changed (non-namespaced, from
# GET /micropod/debug/residue, the machine's socket only) are measured with
# kind running and with kind and dind running, and recorded in sysctls.json.
# kind create→Ready times go to timings.tsv.
#
# --payload           a payload directory; default: the rig's known-good
#                     payload, cloned (read only)
# --engine-from-tree  build this checkout's guest/runner into the cloned
#                     payload (and copy ci/runner's start.sh and config)
# Environment: GATE_ROOT (/tmp/mpg-nested, a throwaway directory under /tmp),
# GATE_MICROPOD (.build/debug/micropod), GATE_DISK_FROM
# (~/.micropod/ci/worker.ext4), GATE_DOCKER, GATE_KIND, GATE_KUBECTL,
# GATE_API_PORT (19470), GATE_SHIM_PORT (19471), GATE_KIND_PORT (19472: the
# H cluster's API server on the Mac's loopback), GATE_CACHE_DISK (8g),
# GATE_TOOLS (~/.micropod/gates/nested/tools: the job image's downloads).
#
# Receipt: ~/.micropod/gates/nested/<UTC time>/ unless --receipt-dir:
# result.json, *.tsv (one per section), timings.tsv, sysctls.json,
# residue-*.json, logs/.
#
# Safety: as scripts/gates/docker-api.sh — one throwaway machine under
# GATE_ROOT with MICROPOD_LINK_DOCKER_SOCK=0 and its own MICROPOD_API_SOCK,
# API and shim ports, stopped and removed at exit (also on an interrupt). The
# rig (~/.micropod/hvf, ~/.micropod/docker.sock, ~/.micropod/api.sock, port
# 45454) is never started, stopped, repointed or written.
#
# Exit status: 0 nothing failed, 1 a check failed, 2 the gate could not run.
set -o pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
GATE="$HERE/nested"
REPO="$(cd "$HERE/../.." && pwd)"
PAYLOAD_SRC=""
FROM_TREE=0
CPUS=8
MEM=16384
ONLY="U,H,J,T,D,P,C"
KEEP=0
TS="$(date -u +%Y%m%dT%H%M%SZ)"
R="$HOME/.micropod/gates/nested/$TS"
KIND_VERSION=v0.32.0
KUBECTL_VERSION=v1.36.1
NODE_IMAGE="kindest/node:v1.36.1@sha256:3489c7674813ba5d8b1a9977baea8a6e553784dab7b84759d1014dbd78f7ebd5"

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
want() { case ",$ONLY," in *",$1,"*) return 0 ;; esac; return 1; }
if { want U || want H || want T; } && ! want J; then ONLY="$ONLY,J"; fi
if want C && ! want T; then echo "C removes T's job: --only C needs T" >&2 && exit 2; fi

BASE="${GATE_ROOT:-/tmp/mpg-nested}"
case "$BASE" in
*/ | *//* | */./* | */. | */../* | */..) echo "GATE_ROOT must be a plain directory under /tmp" >&2 && exit 2 ;;
/tmp/?* | /private/tmp/?*) ;;
*) echo "GATE_ROOT must be a throwaway directory under /tmp (got '$BASE')" >&2 && exit 2 ;;
esac
MARKER=.micropod-gate-nested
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
TOOLS="${GATE_TOOLS:-$HOME/.micropod/gates/nested/tools}"
if [ -n "${GATE_DOCKER:-}" ]; then DOCKER=$GATE_DOCKER; elif [ -x /opt/homebrew/bin/docker ]; then DOCKER=/opt/homebrew/bin/docker; else DOCKER="$(command -v docker)"; fi
KIND="${GATE_KIND:-$(command -v kind)}"
KUBECTL="${GATE_KUBECTL:-$(command -v kubectl)}"
RUN="nd$(date +%s)"

if [ -z "$PAYLOAD_SRC" ]; then
    KG="$HOME/.micropod/hvf/known-good"
    [ -L "$KG" ] && PAYLOAD_SRC="$HOME/.micropod/hvf/$(readlink "$KG")"
fi
for need in "$M" "$DOCKER"; do [ -x "$need" ] || { echo "missing executable $need" >&2 && exit 2; }; done
if want H || want U; then
    for need in "$KIND" "$KUBECTL"; do [ -x "$need" ] || { echo "missing kind or kubectl on the Mac (GATE_KIND, GATE_KUBECTL)" >&2 && exit 2; }; done
    case "$("$KIND" version 2>&1)" in "kind $KIND_VERSION "*) ;; *) echo "the Mac's kind is not $KIND_VERSION: $("$KIND" version 2>&1)" >&2 && exit 2 ;; esac
fi
for need in micropod-vmm Image mp-hvf-init.cpio tools/runner/start.sh; do
    [ -f "$PAYLOAD_SRC/$need" ] || { echo "payload '$PAYLOAD_SRC' lacks $need (pass --payload)" >&2 && exit 2; }
done
[ -f "$DISK_FROM" ] || { echo "missing OS disk image $DISK_FROM" >&2 && exit 2; }

mkdir -p "$R/logs" || exit 2
R="$(cd "$R" && pwd)"
exec > >(tee -a "$R/logs/harness.log") 2>&1
log() { printf '%s nested: %s\n' "$(date +%H:%M:%S)" "$*"; }

export MICROPOD_HVF_ROOT="$MROOT"
export MICROPOD_RUNTIMES_CONFIG="$TMPD/runtimes.json"
export MICROPOD_CLI="$M"
export MICROPOD_DOCKER_SOCK="$MROOT/canonical-docker.sock"
export MICROPOD_LINK_DOCKER_SOCK=0
export MICROPOD_API_SOCK="$BASE/api.sock"
export MICROPOD_API_PORT="${GATE_API_PORT:-19470}"
export MICROPOD_SHIM_TCP_PORT="${GATE_SHIM_PORT:-19471}"
export MICROPOD_CI_HOME="$BASE/ci"
export MICROPOD_HVF_AUTOSTART=0
export MICROPOD_NO_UPDATE_NOTIFIER=1
export PYTHONDONTWRITEBYTECODE=1
unset MICROPOD_DEFAULT_RUNTIME DOCKER_CONTEXT BUILDX_BUILDER DOCKER_BUILDKIT KUBECONFIG KIND_EXPERIMENTAL_PROVIDER
export DOCKER_HOST="unix://$SOCK"
export DOCKER_CONFIG="$TMPD/docker"
export PATH="$(dirname "$DOCKER"):$PATH"
KIND_PORT="${GATE_KIND_PORT:-19472}"
RIG_LINK_BEFORE="$(readlink "$HOME/.micropod/docker.sock" 2>/dev/null || echo absent)"

remove_tree() { [ ! -e "$1" ] || { chmod -R u+w "$1" 2>/dev/null; rm -rf "$1"; }; }
ABORTED=""
write_result() {
    python3 -I - "$R" "$TS" "$BASE" "$ABORTED" "$CPUS" "$MEM" "$ONLY" <<'PY'
import datetime, glob, json, os, sys
r, ts, base, aborted, cpus, mem, only = sys.argv[1:]
sections = {}
for path in sorted(glob.glob(os.path.join(r, "*.tsv"))):
    name = os.path.basename(path)[:-4]
    if name == "timings":
        continue
    rows = []
    for line in open(path):
        f = line.rstrip("\n").split("\t")
        if len(f) >= 2:
            rows.append({"id": f[0], "verdict": {"ok": "pass", "noted": "noted"}.get(f[1], "fail"), "message": f[2] if len(f) > 2 else ""})
    sections[name] = rows
timings = []
if os.path.exists(os.path.join(r, "timings.tsv")):
    for line in open(os.path.join(r, "timings.tsv")):
        f = line.rstrip("\n").split("\t")
        if len(f) >= 5:
            timings.append({"where": f[0], "cluster": f[1], "nodes": int(f[2]), "createSeconds": float(f[3]), "readySeconds": float(f[4])})
sysctls = None
if os.path.exists(os.path.join(r, "sysctls.json")):
    sysctls = json.load(open(os.path.join(r, "sysctls.json")))
summary = {k: {v: sum(1 for x in rows if x["verdict"] == v) for v in ("pass", "fail", "noted")} for k, rows in sections.items()}
bad = [k + " " + x["id"] for k, rows in sections.items() for x in rows if x["verdict"] == "fail"]
verdict = "error" if aborted else ("fail" if bad or not sections else "pass")
json.dump({"gate": "nested: privileged containers (kind, docker-in-docker) on the machine's socket and a trusted job's",
           "receipt": r, "started": datetime.datetime.strptime(ts, "%Y%m%dT%H%M%SZ").replace(tzinfo=datetime.timezone.utc).isoformat(),
           "finished": datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="seconds"),
           "machine": {"cpus": int(cpus), "memoryMiB": int(mem)}, "only": only, "throwawayRoot": base, "aborted": aborted or None,
           "verdict": verdict, "summary": summary, "failed": bad, "timings": timings, "sysctls": sysctls, "sections": sections},
          open(os.path.join(r, "result.json"), "w"), indent=2)
print("result: %s" % verdict + (" (aborted: %s)" % aborted if aborted else ""))
for k, s in summary.items():
    print("  %-12s %3d pass %3d fail %3d noted" % (k, s["pass"], s["fail"], s["noted"]))
for t in timings:
    print("  kind %-10s %-14s %d node(s): create %5.1fs, Ready %5.1fs" % (t["where"], t["cluster"], t["nodes"], t["createSeconds"], t["readySeconds"]))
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
        "$M" machine logs -n 2000 >"$R/logs/console-tail.log" 2>&1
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
trap 'exit 130' INT TERM HUP
abort() { ABORTED=$1 && log "ABORT: $1" && exit 2; }

# row FILE ID ok|fail|noted MESSAGE: one check's line in a section's receipt.
row() { printf '%s\t%s\t%s\n' "$2" "$3" "$(printf '%s' "$4" | tr '\t\r\n' '   ' | cut -c1-600)" >>"$R/$1.tsv"; }
# refused FILE ID WANT CMD...: CMD fails, saying WANT and how the owner
# allows privileged containers.
refused() {
    local file=$1 id=$2 want=$3 out rc
    shift 3
    out="$("$@" 2>&1)"
    rc=$?
    if [ "$rc" != 0 ] && [[ $out == *"$want"* ]] && [[ $out == *"micropod machine cache policy --privileged"* ]]; then row "$file" "$id" ok "exit $rc: $out"
    else row "$file" "$id" fail "exit $rc: $out"; fi
}
# caps SOCKET-URL: MicropodCapabilities of GET /version on the machine's socket.
caps() { curl -s -m 10 --unix-socket "$SOCK" http://d/version | python3 -c 'import json,sys; print(" ".join(json.load(sys.stdin).get("MicropodCapabilities") or []))'; }
residue() { curl -s -m 60 --unix-socket "$SOCK" http://d/micropod/debug/residue >"$R/residue-$1.json" || log "no residue snapshot $1"; }
set_privileged() {
    "$M" machine cache policy --privileged "$1" >>"$R/logs/policy.log" 2>&1 || abort "machine cache policy --privileged $1 was refused: $(tail -1 "$R/logs/policy.log")"
    local want=yes
    [ "$1" = off ] && want=no
    for _ in $(seq 1 40); do
        case " $(caps) " in *" privileged-containers "*) [ "$want" = yes ] && return 0 ;; *) [ "$want" = no ] && return 0 ;; esac
        sleep 0.5
    done
    abort "the engine did not take privilegedContainers $1 within 20s (capabilities: $(caps))"
}
# job NAME TRUST [docker run args...]: a job container with its own socket,
# as a Linux runner starts one (TRUST "" for the policy's default).
job() {
    local name=$1 trust=$2
    shift 2
    "$DOCKER" run -d --name "$name" ${trust:+--label io.micropod.cache.trust=$trust} -v /var/run/docker.sock:/var/run/docker.sock "$@" >"$R/logs/job-$name.log" 2>&1
}

log "receipt $R"
log "throwaway root $BASE; $CPUS CPUs, $MEM MiB; payload $PAYLOAD_SRC; sections $ONLY"
# A machine an earlier run left behind (it was interrupted past its trap).
if [ -f "$MROOT/machine.json" ]; then log "stopping a throwaway machine an earlier run left in $MROOT" && "$M" machine stop >/dev/null 2>&1; fi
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
        -ldflags "-X main.engineCommit=$(git -C "$REPO" rev-parse HEAD)-tree" -o "$runner/bin/job" .) >"$R/logs/engine-build.log" 2>&1 ||
        { tail -20 "$R/logs/engine-build.log"; abort "the engine did not build"; }
fi
if want H && lsof -nP -iTCP:"$KIND_PORT" -sTCP:LISTEN >/dev/null 2>&1; then abort "the kind API server's port $KIND_PORT is taken on the Mac (GATE_KIND_PORT)"; fi

# The job image's tools, fetched once and checked against their sha256.
if want J; then
    mkdir -p "$TOOLS" "$TMPD/job-image" || abort "cannot create $TOOLS"
    fetch() { # NAME URL SHA-URL
        local f="$TOOLS/$1" sum
        if [ ! -f "$f" ]; then
            curl -fsSL -o "$f.part" "$2" && mv "$f.part" "$f" || { rm -f "$f.part"; return 1; }
        fi
        sum="$(curl -fsSL "$3" | awk '{print $1}')"
        [ -n "$sum" ] && [ "$(shasum -a 256 "$f" | awk '{print $1}')" = "$sum" ] || { rm -f "$f"; return 1; }
        install -m 0755 "$f" "$TMPD/job-image/${1%%-*}"
    }
    fetch "kind-$KIND_VERSION-linux-arm64" "https://github.com/kubernetes-sigs/kind/releases/download/$KIND_VERSION/kind-linux-arm64" \
        "https://github.com/kubernetes-sigs/kind/releases/download/$KIND_VERSION/kind-linux-arm64.sha256sum" || abort "cannot fetch kind $KIND_VERSION linux/arm64"
    fetch "kubectl-$KUBECTL_VERSION-linux-arm64" "https://dl.k8s.io/release/$KUBECTL_VERSION/bin/linux/arm64/kubectl" \
        "https://dl.k8s.io/release/$KUBECTL_VERSION/bin/linux/arm64/kubectl.sha256" || abort "cannot fetch kubectl $KUBECTL_VERSION linux/arm64"
    cp "$GATE/kind.sh" "$GATE/dind.sh" "$GATE/neighbour.sh" "$TMPD/job-image/"
    printf 'FROM docker:28-cli\nRUN apk add --no-cache curl\nCOPY kind kubectl /usr/local/bin/\nCOPY kind.sh dind.sh neighbour.sh /gate/\n' >"$TMPD/job-image/Dockerfile"
fi

"$M" machine install --vmm "$STAGE/payload/micropod-vmm" --kernel "$STAGE/payload/Image" --initrd "$STAGE/payload/mp-hvf-init.cpio" \
    --tools "$STAGE/payload/tools" --disk-from "$DISK_FROM" --cache-disk-size "${GATE_CACHE_DISK:-8g}" --cpus "$CPUS" --memory-mib "$MEM" --workspace "$WS" >"$R/logs/install.log" 2>&1 ||
    { cat "$R/logs/install.log"; abort "machine install failed"; }
python3 - "$MROOT/machine.json" <<'PY' || abort "cannot set the disk flush mode"
import json, sys
config = json.load(open(sys.argv[1]))
config["osDiskFlush"] = "fsync"
json.dump(config, open(sys.argv[1], "w"), indent=2)
PY
"$M" machine cache policy --default-trust untrusted --docker-socket any --default-limits none >"$R/logs/policy.log" 2>&1 || { cat "$R/logs/policy.log"; abort "the policy was refused"; }
"$M" machine start --timeout 300 >"$R/logs/machine-start.log" 2>&1 || { tail -20 "$R/logs/machine-start.log"; abort "machine start failed"; }
for _ in $(seq 1 240); do curl -s -m 2 --unix-socket "$SOCK" http://d/_ping 2>/dev/null | grep -q OK && break; sleep 0.5; done
curl -s -m 5 --unix-socket "$SOCK" http://d/version >"$R/logs/version.json" || abort "the engine never answered"
log "engine $(python3 -c "import json,sys; print(json.load(open(sys.argv[1])).get('GitCommit'))" "$R/logs/version.json"); kernel $(curl -s -m 5 --unix-socket "$SOCK" http://d/info | python3 -c 'import json,sys; print(json.load(sys.stdin).get("KernelVersion"))')"
pull_pids=()
for image in alpine:3.20 busybox:1.36 nginx:alpine docker:28-cli docker:28-dind "$NODE_IMAGE"; do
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
# The machine as it runs with builds: BuildKit started (a build), before the
# baseline every later snapshot is held to.
WARM="$TMPD/warm"
mkdir -p "$WARM" && printf 'FROM busybox:1.36\nRUN echo warm-%s >/stamp\n' "$RUN" >"$WARM/Dockerfile"
"$DOCKER" build -q -t "nested-warm:$RUN" "$WARM" >"$R/logs/warm-build.log" 2>&1 || abort "the warm-up build failed: $(tail -1 "$R/logs/warm-build.log")"
if want J; then
    "$DOCKER" build -t "nested-job:$RUN" "$TMPD/job-image" >"$R/logs/job-image.log" 2>&1 || abort "the job image did not build: $(tail -3 "$R/logs/job-image.log")"
fi
"$DOCKER" ps -aq | wc -l | tr -d ' ' >"$TMPD/containers-before"
"$DOCKER" network ls -q | sort >"$TMPD/networks-before"
"$DOCKER" volume ls -q | sort >"$TMPD/volumes-before"
residue baseline

# ---- U: no policy ------------------------------------------------------------
if want U; then
    log "U: privilegedContainers unset"
    case " $(caps) " in
    *" privileged-containers "*) row unset caps fail "the machine's socket reports privileged-containers with no policy" ;;
    *) row unset caps ok "the machine's socket does not report privileged-containers: $(caps)" ;;
    esac
    refused unset host.privileged "--privileged is not available" "$DOCKER" run --rm --privileged alpine:3.20 true
    refused unset host.cap-add "--cap-add NET_ADMIN is not available" "$DOCKER" run --rm --cap-add NET_ADMIN alpine:3.20 true
    refused unset host.device "--device /dev/fuse is not available" "$DOCKER" run --rm --device /dev/fuse alpine:3.20 true
    refused unset host.security-opt "--security-opt seccomp=unconfined is not available" "$DOCKER" run --rm --security-opt seccomp=unconfined alpine:3.20 true
    "$DOCKER" run -d --name "nested-u-$RUN" alpine:3.20 sleep 600 >/dev/null 2>&1
    refused unset host.exec-privileged "docker exec --privileged is not available" "$DOCKER" exec --privileged "nested-u-$RUN" true
    "$DOCKER" rm -f "nested-u-$RUN" >/dev/null 2>&1
    # kind's network: IPv6 first, answered with the words it falls back on.
    out="$("$DOCKER" network create -d=bridge --ipv6 --subnet fc00:f853:ccd:e793::/64 "nested-v6-$RUN" 2>&1)"
    if [[ $out == "Error response from daemon: Cannot read IPv6 setup for bridge"* ]]; then row unset ipv6 ok "$out"
    else row unset ipv6 fail "$out"; "$DOCKER" network rm "nested-v6-$RUN" >/dev/null 2>&1; fi
    if "$DOCKER" network create -d=bridge -o com.docker.network.bridge.enable_ip_masquerade=true -o com.docker.network.driver.mtu=1500 "nested-v4-$RUN" >"$R/logs/net-v4.log" 2>&1; then
        v6="$("$DOCKER" network inspect -f '{{.EnableIPv6}}' "nested-v4-$RUN" 2>&1)"
        if [ "$v6" = false ]; then row unset ipv4-network ok "kind's IPv4 network create taken; inspect EnableIPv6 false"
        else row unset ipv4-network fail "inspect EnableIPv6: $v6"; fi
        "$DOCKER" network rm "nested-v4-$RUN" >/dev/null 2>&1
    else
        row unset ipv4-network fail "$(tail -1 "$R/logs/net-v4.log")"
    fi
    # kind itself: its network falls back to IPv4, its node is refused.
    out="$(KUBECONFIG="$TMPD/kc-unset" "$KIND" create cluster --name nested-unset --image "$NODE_IMAGE" 2>&1)"
    rc=$?
    if [ "$rc" != 0 ] && [[ $out == *"--privileged is not available"* ]]; then row unset kind ok "kind create cluster failed on the refusal: $(printf '%s' "$out" | grep -m1 -- '--privileged is not available')"
    else row unset kind fail "exit $rc: $(printf '%s' "$out" | tail -3)"; fi
    "$KIND" delete cluster --name nested-unset >/dev/null 2>&1
    "$DOCKER" network rm kind >/dev/null 2>&1
    # A trusted job's own socket.
    if job "nested-ut-$RUN" trusted "nested-job:$RUN" sleep 600; then
        jcaps="$("$DOCKER" exec "nested-ut-$RUN" curl -s --unix-socket /var/run/docker.sock http://d/version 2>&1)"
        if [[ $jcaps == *MicropodCapabilities* && $jcaps != *'"privileged-containers"'* ]]; then row unset family.caps ok "a trusted job's socket does not report privileged-containers"
        else row unset family.caps fail "a trusted job's /version: $jcaps"; fi
        refused unset family.privileged "--privileged is not available" "$DOCKER" exec "nested-ut-$RUN" docker run --rm --privileged alpine:3.20 true
        refused unset family.exec-privileged "docker exec --privileged is not available" "$DOCKER" exec "nested-ut-$RUN" sh -c 'docker run -d --name x alpine:3.20 sleep 60 >/dev/null && docker exec --privileged x true; r=$?; docker rm -f x >/dev/null; exit $r'
    else
        row unset family.privileged fail "the trusted job did not start: $(tail -1 "$R/logs/job-nested-ut-$RUN.log")"
    fi
    "$DOCKER" rm -f "nested-ut-$RUN" >/dev/null 2>&1
fi

# ---- H: the machine's socket -------------------------------------------------
if want H; then
    log "H: privilegedContainers host"
    set_privileged host
    row host caps ok "the machine's socket reports privileged-containers: $(caps)"
    if job "nested-ht-$RUN" trusted "nested-job:$RUN" sleep 600; then
        jcaps="$("$DOCKER" exec "nested-ht-$RUN" curl -s --unix-socket /var/run/docker.sock http://d/version 2>&1)"
        if [[ $jcaps == *MicropodCapabilities* && $jcaps != *'"privileged-containers"'* ]]; then row host family.caps ok "under host, a trusted job's socket does not report privileged-containers"
        else row host family.caps fail "under host, a trusted job's /version: $jcaps"; fi
        refused host family.privileged "--privileged is not available" "$DOCKER" exec "nested-ht-$RUN" docker run --rm --privileged alpine:3.20 true
    else
        row host family.privileged fail "the trusted job did not start: $(tail -1 "$R/logs/job-nested-ht-$RUN.log")"
    fi
    "$DOCKER" rm -f "nested-ht-$RUN" >/dev/null 2>&1
    "$DOCKER" run -d --name "nested-hx-$RUN" alpine:3.20 sleep 600 >/dev/null 2>&1
    eff="$("$DOCKER" exec --privileged "nested-hx-$RUN" sh -c 'grep CapEff /proc/self/status' 2>&1)"
    plain="$("$DOCKER" exec "nested-hx-$RUN" sh -c 'grep CapEff /proc/self/status' 2>&1)"
    if [[ $eff == *000001ffffffffff* || $eff == *000003ffffffffff* ]] && [ "$eff" != "$plain" ]; then row host exec-privileged ok "exec --privileged: $eff (without: $plain)"
    else row host exec-privileged fail "exec --privileged: $eff (without: $plain)"; fi
    "$DOCKER" rm -f "nested-hx-$RUN" >/dev/null 2>&1
    # kind from the Mac.
    LOADDIR="$TMPD/load-host"
    mkdir -p "$LOADDIR" && printf 'FROM busybox:1.36\nRUN echo loaded-host-%s >/stamp\n' "$RUN" >"$LOADDIR/Dockerfile"
    "$DOCKER" build -q -t "nested-load-host:$RUN" "$LOADDIR" >"$R/logs/load-host-build.log" 2>&1 || row host load-build fail "$(tail -1 "$R/logs/load-host-build.log")"
    export KIND_DIR="$TMPD/kind-host"
    PATH="$(dirname "$KIND"):$(dirname "$KUBECTL"):$PATH" KIND_API_PORT="$KIND_PORT" sh "$GATE/kind.sh" create nested-h 1 >>"$R/host.tsv" 2>"$R/logs/kind-host-create.log"
    if [ -f "$KIND_DIR/timing" ]; then
        printf 'mac\t%s\n' "$(cat "$KIND_DIR/timing")" >>"$R/timings.tsv"
        PATH="$(dirname "$KIND"):$(dirname "$KUBECTL"):$PATH" KIND_LOAD_IMAGE="nested-load-host:$RUN" KIND_LOAD_STAMP="loaded-host-$RUN" \
            sh "$GATE/kind.sh" checks nested-h >>"$R/host.tsv" 2>"$R/logs/kind-host-checks.log"
        residue host-kind
        "$DOCKER" ps -a --filter label=io.x-k8s.kind.cluster=nested-h --format '{{.Names}}' | while read -r n; do
            "$DOCKER" inspect "$n" >"$R/logs/inspect-$n.json" 2>&1
            "$DOCKER" exec "$n" sh -c 'cat /proc/self/status | grep -E "^(Cap|Seccomp|NoNewPrivs)"; cat /proc/self/cgroup; mount | grep -E " /sys | /sys/fs/cgroup | /lib/modules "; ls -la /dev | head -40' >"$R/logs/node-$n.txt" 2>&1
        done
    fi
    PATH="$(dirname "$KIND"):$(dirname "$KUBECTL"):$PATH" sh "$GATE/kind.sh" delete nested-h >>"$R/host.tsv" 2>"$R/logs/kind-host-delete.log"
    unset KIND_DIR
    "$DOCKER" image rm -f "nested-load-host:$RUN" >/dev/null 2>&1
    "$DOCKER" network rm kind >/dev/null 2>&1
    sleep 2
    residue host-after
fi

# ---- T, D, P: a trusted job's own socket --------------------------------------
TJOB="nested-tjob-$RUN"
JOBNET="nested-jobnet-$RUN"
DIND="nested-dind"
if want T; then
    log "T: privilegedContainers trusted"
    set_privileged trusted
    "$DOCKER" network create --subnet 10.91.251.0/24 "$JOBNET" >"$R/logs/jobnet.log" 2>&1 || abort "cannot create the job network: $(tail -1 "$R/logs/jobnet.log")"
    # The policy's default tier (untrusted) is refused.
    if job "nested-uj-$RUN" "" --network "$JOBNET" "nested-job:$RUN" sleep 600; then
        refused trusted untrusted.privileged "--privileged is not available" "$DOCKER" exec "nested-uj-$RUN" docker run --rm --privileged alpine:3.20 true
    else
        row trusted untrusted.privileged fail "the untrusted job did not start: $(tail -1 "$R/logs/job-nested-uj-$RUN.log")"
    fi
    "$DOCKER" rm -f "nested-uj-$RUN" >/dev/null 2>&1
    job "$TJOB" trusted --network "$JOBNET" "nested-job:$RUN" sleep 14400 || abort "the trusted job did not start: $(tail -1 "$R/logs/job-$TJOB.log")"
    in_job() { "$DOCKER" exec "$@"; }
    jcaps="$(in_job "$TJOB" curl -s --unix-socket /var/run/docker.sock http://d/version 2>&1)"
    if [[ $jcaps == *'"privileged-containers"'* ]]; then row trusted job.caps ok "the trusted job's socket reports privileged-containers"
    else row trusted job.caps fail "the trusted job's /version: $jcaps"; fi
    # A buildx --load build in the job, kind-loaded into its cluster.
    out="$(in_job "$TJOB" sh -c "printf 'FROM busybox:1.36\nRUN echo from-job-$RUN >/stamp\n' | docker buildx build --load -t nested-fromjob:$RUN -" 2>&1)"
    if in_job "$TJOB" docker image inspect "nested-fromjob:$RUN" >/dev/null 2>&1; then row trusted job.buildx-load ok "docker buildx build --load in the job"
    else row trusted job.buildx-load fail "$(printf '%s' "$out" | tail -3)"; fi
    # A docker-container builder asks for --privileged: still its stand-in.
    if in_job "$TJOB" docker buildx create --name "nested-builder" --driver docker-container --bootstrap >"$R/logs/buildx-create.log" 2>&1; then
        sb="$(in_job "$TJOB" docker inspect -f '{{.HostConfig.Privileged}} {{index .Config.Labels "io.micropod.stand-in"}}' buildx_buildkit_nested-builder0 2>&1)"
        if [ "$sb" = "false buildkitd" ]; then row trusted job.buildx-stand-in ok "a docker-container builder is still the unprivileged stand-in under trusted"
        else row trusted job.buildx-stand-in fail "the builder container: $sb"; fi
    else
        row trusted job.buildx-stand-in fail "docker buildx create --driver docker-container: $(tail -2 "$R/logs/buildx-create.log")"
    fi
    in_job "$TJOB" docker buildx rm nested-builder >/dev/null 2>&1
    # Two nodes: create, checks, delete.
    in_job "$TJOB" sh /gate/kind.sh create nested-t2 2 >>"$R/trusted.tsv" 2>"$R/logs/kind-t2-create.log"
    t="$(in_job "$TJOB" cat /tmp/kind-nested-t2/timing 2>/dev/null)"
    if [ -n "$t" ]; then
        printf 'job\t%s\n' "$t" >>"$R/timings.tsv"
        in_job -e KIND_LOAD_IMAGE="nested-fromjob:$RUN" -e KIND_LOAD_STAMP="from-job-$RUN" "$TJOB" sh /gate/kind.sh checks nested-t2 2 >>"$R/trusted.tsv" 2>"$R/logs/kind-t2-checks.log"
        residue trusted-kind2
    fi
    in_job "$TJOB" sh /gate/kind.sh delete nested-t2 >>"$R/trusted.tsv" 2>"$R/logs/kind-t2-delete.log"
    in_job "$TJOB" docker network rm kind >/dev/null 2>&1
    if want D; then
        log "D: docker:dind in the trusted job"
        in_job "$TJOB" sh /gate/dind.sh up "$DIND" "$JOBNET" >>"$R/dind.tsv" 2>"$R/logs/dind-up.log" &&
            in_job "$TJOB" sh /gate/dind.sh checks "$DIND" "$JOBNET" >>"$R/dind.tsv" 2>"$R/logs/dind-checks.log"
        in_job "$TJOB" docker logs "$DIND" >"$R/logs/dind-daemon.log" 2>&1
    fi
    # One node, left running for P and C.
    in_job "$TJOB" sh /gate/kind.sh create nested-t1 1 >>"$R/trusted.tsv" 2>"$R/logs/kind-t1-create.log"
    t="$(in_job "$TJOB" cat /tmp/kind-nested-t1/timing 2>/dev/null)"
    [ -n "$t" ] && printf 'job\t%s\n' "$t" >>"$R/timings.tsv"
    residue trusted-running
    if want P; then
        log "P: an untrusted job beside it"
        P2NET="nested-pnet-$RUN"
        "$DOCKER" network create --subnet 10.91.252.0/24 "$P2NET" >/dev/null 2>&1
        if job "nested-pj-$RUN" "" --network "$P2NET" "nested-job:$RUN" sleep 600; then
            in_job -e NEIGHBOUR_UNREACHABLE="http://$DIND:8080/ https://nested-t1-control-plane:6443/" "nested-pj-$RUN" \
                sh /gate/neighbour.sh nested-t1-control-plane "$DIND" >>"$R/neighbour.tsv" 2>"$R/logs/neighbour.log"
        else
            row neighbour start fail "the untrusted job did not start: $(tail -1 "$R/logs/job-nested-pj-$RUN.log")"
        fi
        # The trusted job's cluster still answers after it.
        if in_job "$TJOB" sh -c 'KUBECONFIG=/tmp/kind-nested-t1/kubeconfig kubectl get nodes --no-headers' >"$R/logs/t1-after-neighbour.log" 2>&1 &&
            grep -q ' Ready ' "$R/logs/t1-after-neighbour.log"; then row neighbour trusted-unaffected ok "the trusted job's node still Ready: $(cat "$R/logs/t1-after-neighbour.log")"
        else row neighbour trusted-unaffected fail "$(cat "$R/logs/t1-after-neighbour.log")"; fi
        "$DOCKER" rm -f "nested-pj-$RUN" >/dev/null 2>&1
        "$DOCKER" network rm "$P2NET" >/dev/null 2>&1
    fi
fi

# ---- C: the trusted job removed ------------------------------------------------
if want C; then
    log "C: the trusted job removed through the machine's socket"
    family="$("$DOCKER" ps -a --format '{{.Names}}' | grep -E '^(nested-t1-|nested-dind)' | tr '\n' ' ')"
    "$DOCKER" ps -a --format '{{.ID}} {{.Names}} {{.Status}} {{.Labels}}' >"$R/logs/containers-before-rm.log" 2>&1
    t0=$(python3 -c 'import time; print(time.time())')
    "$DOCKER" rm -f "$TJOB" >"$R/logs/tjob-rm.log" 2>&1
    rc=$?
    gone=""
    for _ in $(seq 1 240); do
        n="$("$DOCKER" ps -aq | wc -l | tr -d ' ')"
        [ "$n" -le "$(cat "$TMPD/containers-before")" ] && gone=1 && break
        sleep 0.5
    done
    t1=$(python3 -c 'import time; print(time.time())')
    "$DOCKER" network rm "$JOBNET" >/dev/null 2>&1
    "$DOCKER" ps -a --format '{{.ID}} {{.Names}} {{.Status}}' >"$R/logs/containers-after-rm.log" 2>&1
    if [ "$rc" = 0 ] && [ -n "$gone" ]; then row cleanup family ok "docker rm -f of the trusted job removed its family in $(python3 -c "print(round($t1 - $t0, 1))")s (its family before: ${family:-none})"
    else row cleanup family fail "rm exit $rc: $(tail -1 "$R/logs/tjob-rm.log"); containers left: $(cat "$R/logs/containers-after-rm.log" | tr '\n' ';')"; fi
    "$DOCKER" network ls -q | sort >"$TMPD/networks-after"
    "$DOCKER" volume ls -q | sort >"$TMPD/volumes-after"
    nets="$(comm -13 "$TMPD/networks-before" "$TMPD/networks-after" | tr '\n' ' ')"
    vols="$(comm -13 "$TMPD/volumes-before" "$TMPD/volumes-after" | tr '\n' ' ')"
    if [ -z "$nets$vols" ]; then row cleanup networks-volumes ok "no network and no volume left"
    else row cleanup networks-volumes fail "networks left: ${nets:-none}; volumes left: ${vols:-none}"; fi
    sleep 3
    residue after
fi

# ---- residue and the kernel settings, held to the baseline ---------------------
python3 -I - "$R" <<'PY'
import collections, json, os, re, sys
r = sys.argv[1]
def load(name):
    p = os.path.join(r, "residue-%s.json" % name)
    try:
        return json.load(open(p))
    except Exception:
        return None
base = load("baseline")
if base is None:
    sys.exit(0)
# Settings that move on their own, or with any container: not a privileged
# container's change.
volatile = ("kernel.random.", "fs.dentry-state", "fs.inode-nr", "fs.inode-state", "fs.file-nr", "kernel.ns_last_pid",
            "fs.aio-nr", "kernel.pty.nr", "fs.quota.", "kernel.sched_domain.", "vm.stat_refresh", "fs.dentry-negative",
            "kernel.keys.persistent_keyring_expiry", "kernel.shm_next_id", "kernel.msg_next_id", "kernel.sem_next_id",
            "net.netfilter.nf_conntrack_count")
# A setting the baseline had, whose value changed (a new network
# interface's settings, a bridge or veth of a container network, are new
# keys, not changes).
def diff(a, b):
    out = {}
    for k in sorted(set(a) & set(b)):
        if k.startswith(volatile) or a.get(k) == b.get(k):
            continue
        out[k] = [a.get(k), b.get(k)]
    return out
measured = {}
for name in ("host-kind", "trusted-kind2", "trusted-running"):
    snap = load(name)
    if snap:
        new = sorted(set(snap["sysctls"]) - set(base["sysctls"]))
        measured[name] = {"changed": diff(base["sysctls"], snap["sysctls"]), "engine_tracked_changes": snap.get("sysctls_changed"),
                          "new_keys": len(new), "new_key_groups": sorted({".".join(k.split(".")[:4]) for k in new})[:40]}
json.dump(measured, open(os.path.join(r, "sysctls.json"), "w"), indent=2)
rows = []
# Pods come and go under any engine (its pool of ready pods is refilled with
# new IDs): mount points and cgroups are compared with their IDs blanked, so
# only more of a kind than at the baseline counts.
def shape(path):
    path = re.sub(r"[0-9a-f]{12,64}", "ID", path)
    return re.sub(r"cni-[0-9a-f-]{36}", "cni-ID", path)
# What a privileged container's work would leave running.
nested = re.compile(r"^(dockerd|kubelet|kube-|etcd|systemd|kindnetd|coredns|local-path|docker-proxy|nginx|containerd$|containerd-shim)")
def held(name, label):
    snap = load(name)
    if snap is None:
        return
    procs = collections.Counter(snap["processes"]) - collections.Counter(base["processes"])
    mounts = collections.Counter(map(shape, snap["mounts"])) - collections.Counter(map(shape, base["mounts"]))
    cgroups = sorted((collections.Counter(map(shape, snap.get("cgroups_populated") or [])) - collections.Counter(map(shape, base.get("cgroups_populated") or []))).elements())
    empty = sorted((collections.Counter(map(shape, snap["cgroups"])) - collections.Counter(map(shape, base["cgroups"]))).elements())
    netns = snap["net_namespaces"] - base["net_namespaces"]
    tracked = snap.get("sysctls_changed") or []
    settings = {k: v for k, v in diff(base["sysctls"], snap["sysctls"]).items() if not k.startswith("net.")}
    def put(check, bad, message):
        rows.append((name + "." + check, "fail" if bad else "ok", message))
    put("processes", any(nested.match(p) for p in procs), "processes beyond the baseline: %s" % (dict(procs) or "none"))
    put("mounts", bool(mounts), "mount points the baseline did not have: %s" % (sorted(mounts) or "none"))
    put("cgroups", bool(cgroups), "cgroups with processes the baseline did not have: %s (cgroups in all: %s)" % (cgroups[:40] or "none", empty[:20] or "none new"))
    put("netns", netns > 0, "network namespaces: %d at the baseline, %d %s" % (base["net_namespaces"], snap["net_namespaces"], label))
    put("sysctls", bool(tracked) or bool(settings), "kernel settings off the baseline %s: %s" % (label, (tracked or settings) or "none"))
held("host-after", "after kind delete on the machine's socket")
held("after", "after the trusted job was removed")
with open(os.path.join(r, "residue.tsv"), "a") as f:
    for row in rows:
        f.write("\t".join(row) + "\n")
for name, m in measured.items():
    print("sysctls %s: %s" % (name, ", ".join("%s %s->%s" % (k, v[0], v[1]) for k, v in m["changed"].items()) or "none"))
PY
if want H || want C; then
    # The guest's own log (the engine's lines) is the machine's console.log;
    # `machine logs` is the VMM's.
    cp "$MROOT/logs/console.log" "$R/logs/console-end.log" 2>/dev/null || "$M" machine logs -n 20000 >"$R/logs/console-end.log" 2>&1
    grep -h 'volume copy-up' "$R/logs/console-end.log" | sed 's/^/  /' >>"$R/logs/copy-up.log"
    restored="$(grep -h 'restored the kernel settings' "$R/logs/console-end.log")"
    if [ -n "$restored" ]; then
        printf '%s\n' "$restored" | while IFS= read -r line; do row residue restore-logged noted "${line#* * }"; done
    else row residue restore-logged fail "the engine logged no restore line, and kind's kubelet changes kernel settings"; fi
fi
log "done"
