#!/bin/bash
# scripts/bench_kind_engines.sh — kind (Kubernetes in Docker) and
# docker-in-docker timed on several Docker engines on one Mac, in interleaved
# rounds, with a receipt.
#
#   scripts/bench_kind_engines.sh [--engines LIST] [--scenarios LIST]
#                                 [--rounds N]
#                                 [--phase all|up|measure|down|report]
#                                 [--cpus N] [--memory-mib N]
#                                 [--receipt-dir DIR] [--report FILE] [--help]
#
# Engines (--engines, comma-separated; default micropod,orbstack,desktop,colima),
# each sized --cpus/--memory-mib (default 8 and 16384):
#   micropod  a throwaway hvf machine exactly as scripts/gates/nested.sh makes
#             one (engine built from this checkout's guest/runner, the rig's
#             known-good payload cloned read-only, default trust untrusted,
#             dockerSocket any, defaultLimits none), policy
#             `--privileged host` for the Mac-side scenarios and `trusted`
#             for the in-job ones
#   orbstack  OrbStack, resized with `orbctl config set cpu|memory_mib` and
#             restarted; restored to its recorded values and restarted at the end
#   desktop   Docker Desktop, its settings-store.json backed up, Cpus and
#             MemoryMiB set, started; quit and the file restored byte for byte
#             at the end
#   colima    a Colima profile `kindbench` (vz, docker runtime,
#             --activate=false); deleted at the end
#
# Scenarios (--scenarios, comma-separated; default A,B,C,D,E,F,G). A-E are
# timed in --rounds rounds (default 7); each round visits every engine once
# per scenario, one engine at a time, the order rotated every round and
# scenario. F and G run once per engine after the rounds.
#   A  one node from the Mac: kind create cluster, node Ready, a 1-replica
#      Deployment of an image already in the node Available, kind delete
#   B  three nodes (a control plane, two workers) from the Mac: create, all
#      Ready, a 30-replica Deployment all Available, delete
#   C  kind load docker-image of a ~200 MB image built on the engine into B's
#      cluster (needs B)
#   D  docker:28-dind --privileged: until `docker info` answers inside it,
#      then a nested `docker load` of a tar and a nested `docker run`
#   E  kind inside a CI job container that has /var/run/docker.sock bound:
#      create, Ready from inside the job, a pod Running (Micropod: a trusted
#      job; the others: the job joined to the `kind` network and
#      `kind export kubeconfig --internal`)
#   F  a second ordinary job beside E's: what of the first job it sees, can
#      remove and whether it may run --privileged (not a timing)
#   G  idle cost: host CPU and resident memory of each engine's VM processes,
#      with no container (all engines at once, 60 s) and with one idle 1-node
#      cluster (one engine at a time, BENCH_G_WINDOWS windows of 90 s from
#      30 s after Ready; BENCH_G_BASELINE=0 skips the no-container window);
#      best effort
# A later --phase measure on the same receipt continues the round numbering
# (--rounds 0 runs only F and G).
#
# Phases (--phase; default all): up brings the engines up and prepares them
# (images pulled, the job and load images built), measure runs the rounds on
# engines already up, down restores every engine this receipt brought up.
# all is up, measure and down, with down also on an interrupt. With up or
# measure alone the engines stay up until `--phase down --receipt-dir DIR`.
# report touches no engine. --report FILE (any phase) writes one JSON of the
# receipt to FILE at the end: engine facts, configuration, every sample, F,
# G, medians, failures and notes.jsonl (hand-written notes on events during
# the run, if the receipt has one).
#
# Environment: GATE_ROOT (/tmp/mpg-kindbench), GATE_MICROPOD
# (.build/debug/micropod), GATE_DISK_FROM (~/.micropod/ci/worker.ext4),
# GATE_API_PORT (19480), GATE_SHIM_PORT (19481), GATE_CACHE_DISK (8g),
# GATE_TOOLS (~/.micropod/gates/nested/tools: kind and kubectl linux/arm64
# for the job image, fetched and checked as nested.sh does).
#
# Receipt: ~/.micropod/bench/kind-engines/<UTC time>/ unless --receipt-dir:
# state/ (each engine's recorded original configuration), engines.json
# (versions, docker info), samples.jsonl (every timed sample with the host's
# 1-minute load average), once.jsonl (F and G), summary.json, logs/,
# kube/ (each engine's private kubeconfig).
#
# Safety: the Micropod machine is nested.sh's throwaway (its own root under
# GATE_ROOT, MICROPOD_LINK_DOCKER_SOCK=0, its own API socket and ports,
# stopped and removed at the end). The rig (~/.micropod/hvf,
# ~/.micropod/docker.sock, ~/.micropod/api.sock, port 45454) is never
# started, stopped, repointed or written. Every engine is addressed by its
# socket (DOCKER_HOST) with a private DOCKER_CONFIG, kind and kubectl with a
# private KUBECONFIG; the current docker context is checked before and after
# every engine start and every sample, and put back if anything moved it.
# Images, networks and volumes this run added to OrbStack and Docker Desktop
# are removed before they are restored.
#
# Exit status: 0 done, 1 a sample failed, 2 the benchmark could not run.
set -o pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
LIB="$HERE/bench_kind_engines"
REPO="$(cd "$HERE/.." && pwd)"
ENGINES="micropod,orbstack,desktop,colima"
SCENARIOS="A,B,C,D,E,F,G"
ROUNDS=7
PHASE=all
REPORT=""
CPUS=8
MEM=16384
TS="$(date -u +%Y%m%dT%H%M%SZ)"
R="$HOME/.micropod/bench/kind-engines/$TS"
KIND_VERSION=v0.32.0
KUBECTL_VERSION=v1.36.1
NODE_IMAGE="kindest/node:v1.36.1@sha256:3489c7674813ba5d8b1a9977baea8a6e553784dab7b84759d1014dbd78f7ebd5"
# Every image a timed step uses, pulled on every engine before any timing.
IMAGES="alpine:3.20 docker:28-cli docker:28-dind python:3.13-slim $NODE_IMAGE"

usage() { sed -n '2,/^set -o pipefail/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//'; }
while [ "$#" -gt 0 ]; do
    case $1 in
    --engines) ENGINES=$2 && shift ;;
    --scenarios) SCENARIOS=$2 && shift ;;
    --rounds) ROUNDS=$2 && shift ;;
    --phase) PHASE=$2 && shift ;;
    --cpus) CPUS=$2 && shift ;;
    --memory-mib) MEM=$2 && shift ;;
    --receipt-dir) R=$2 && shift ;;
    --report) REPORT=$2 && shift ;;
    -h | --help) usage && exit 0 ;;
    *) echo "unknown argument $1 (see --help)" >&2 && exit 2 ;;
    esac
    shift
done
case "$CPUS$MEM$ROUNDS" in *[!0-9]*) echo "--cpus, --memory-mib and --rounds must be numbers" >&2 && exit 2 ;; esac
case $PHASE in all | up | measure | down | report) ;; *) echo "--phase is all, up, measure, down or report" >&2 && exit 2 ;; esac
[ "$PHASE" != report ] || [ -n "$REPORT" ] || { echo "--phase report needs --report FILE" >&2 && exit 2; }
case ${REPORT:-} in "" | /*) ;; *) REPORT="$PWD/$REPORT" ;; esac
for e in ${ENGINES//,/ }; do
    case $e in micropod | orbstack | desktop | colima) ;; *) echo "unknown engine $e" >&2 && exit 2 ;; esac
done
has_engine() { case ",$ENGINES," in *",$1,"*) return 0 ;; esac; return 1; }

BASE="${GATE_ROOT:-/tmp/mpg-kindbench}"
case "$BASE" in
*/ | *//* | */./* | */. | */../* | */..) echo "GATE_ROOT must be a plain directory under /tmp" >&2 && exit 2 ;;
/tmp/?* | /private/tmp/?*) ;;
*) echo "GATE_ROOT must be a throwaway directory under /tmp (got '$BASE')" >&2 && exit 2 ;;
esac
MARKER=.micropod-bench-kind-engines
MROOT="$BASE/m"
STAGE="$BASE/stage"
SOCK_MICROPOD="$MROOT/run/docker.sock"
M="${GATE_MICROPOD:-$REPO/.build/debug/micropod}"
DISK_FROM="${GATE_DISK_FROM:-$HOME/.micropod/ci/worker.ext4}"
TOOLS="${GATE_TOOLS:-$HOME/.micropod/gates/nested/tools}"
if [ -x /opt/homebrew/bin/docker ]; then DOCKER=/opt/homebrew/bin/docker; else DOCKER="$(command -v docker)"; fi
KIND="$(command -v kind)"
KUBECTL="$(command -v kubectl)"
DD_SETTINGS="$HOME/Library/Group Containers/group.com.docker/settings-store.json"
SOCK_ORBSTACK="$HOME/.orbstack/run/docker.sock"
SOCK_DESKTOP="$HOME/.docker/run/docker.sock"
COLIMA_PROFILE=kindbench
SOCK_COLIMA="$HOME/.colima/$COLIMA_PROFILE/docker.sock"

mkdir -p "$R/logs" "$R/state" || exit 2
R="$(cd "$R" && pwd)"
exec > >(tee -a "$R/logs/harness.log") 2>&1
log() { printf '%s kind-engines: %s\n' "$(date +%H:%M:%S)" "$*"; }

# The throwaway machine's environment, set before any micropod command so no
# command can reach the rig.
export MICROPOD_HVF_ROOT="$MROOT"
export MICROPOD_RUNTIMES_CONFIG="$BASE/tmp/runtimes.json"
export MICROPOD_CLI="$M"
export MICROPOD_DOCKER_SOCK="$MROOT/canonical-docker.sock"
export MICROPOD_LINK_DOCKER_SOCK=0
export MICROPOD_API_SOCK="$BASE/api.sock"
export MICROPOD_API_PORT="${GATE_API_PORT:-19480}"
export MICROPOD_SHIM_TCP_PORT="${GATE_SHIM_PORT:-19481}"
export MICROPOD_CI_HOME="$BASE/ci"
export MICROPOD_HVF_AUTOSTART=0
export MICROPOD_NO_UPDATE_NOTIFIER=1
export PYTHONDONTWRITEBYTECODE=1
unset MICROPOD_DEFAULT_RUNTIME DOCKER_CONTEXT BUILDX_BUILDER DOCKER_BUILDKIT KUBECONFIG KIND_EXPERIMENTAL_PROVIDER DOCKER_HOST
# A private docker CLI configuration: no context, no credential helper; the
# buildx plugin from the user's.
export DOCKER_CONFIG="$R/state/docker-config"
mkdir -p "$DOCKER_CONFIG"
[ -f "$DOCKER_CONFIG/config.json" ] ||
    python3 -c 'import json,os,sys; json.dump({"cliPluginsExtraDirs": [os.path.expanduser("~/.docker/cli-plugins")]}, open(sys.argv[1], "w"))' "$DOCKER_CONFIG/config.json"
export PATH="$(dirname "$DOCKER"):$(dirname "$KIND"):$(dirname "$KUBECTL"):$PATH"
export BENCH_R="$R" BENCH_M="$M" BENCH_BASE="$BASE" BENCH_NODE_IMAGE="$NODE_IMAGE" BENCH_LIB="$LIB"

remove_tree() { [ ! -e "$1" ] || { chmod -R u+w "$1" 2>/dev/null; rm -rf "$1"; }; }
dk() { local sock=$1 && shift && DOCKER_HOST="unix://$sock" "$DOCKER" "$@"; }
# The engine's images held only by digest (no tag), as repo@sha256:..., sorted.
digest_refs() { dk "$1" image ls --digests --format '{{.Repository}} {{.Tag}} {{.Digest}}' | awk '$2 == "<none>" && $3 ~ /^sha256:/ {print $1 "@" $3}' | sort -u; }
# The user's current docker context (the rig's tools use it): read from
# ~/.docker/config.json, never written except to put it back.
context_now() { python3 -c 'import json,os; print(json.load(open(os.path.expanduser("~/.docker/config.json"))).get("currentContext",""))' 2>/dev/null; }
CONTEXT_BEFORE="$(cat "$R/state/context-before" 2>/dev/null || { context_now | tee "$R/state/context-before"; })"
context_guard() {
    local now
    now="$(context_now)"
    if [ "$now" != "$CONTEXT_BEFORE" ]; then
        log "CONTEXT MOVED ($1): '$now', was '$CONTEXT_BEFORE'; putting it back"
        printf '%s %s moved the context to %s\n' "$(date +%FT%T)" "$1" "$now" >>"$R/state/context-moves"
        env -u DOCKER_CONFIG "$DOCKER" context use "$CONTEXT_BEFORE" >/dev/null 2>&1 || log "could not put the context back"
    fi
}
# While an engine starts: watch the context every 0.2 s for SECONDS.
context_watch() {
    local name=$1 secs=$2
    # Its output closed: `w=$(context_watch ...)` must not wait for the loop.
    (
        end=$(($(date +%s) + secs))
        while [ "$(date +%s)" -lt "$end" ]; do context_guard "$name start"; sleep 0.2; done
    ) >>"$R/logs/context-watch.log" 2>&1 &
    echo $!
}
vz_pids() { pgrep -f 'com.apple.Virtualization.VirtualMachine' | sort -n | tr '\n' ' '; }
wait_ping() { # SOCKET SECONDS
    local i=0
    while [ "$i" -lt "$(($2 * 2))" ]; do
        dk "$1" info --format '{{.ServerVersion}}' >/dev/null 2>&1 && return 0
        sleep 0.5
        i=$((i + 1))
    done
    return 1
}
state_json() { # ENGINE SOCKET [KEY=VALUE...]
    python3 -I - "$R/state/$1.json" "$@" <<'PY'
import json, sys
path, name, sock = sys.argv[1:4]
d = {"name": name, "socket": sock}
for kv in sys.argv[4:]:
    k, _, v = kv.partition("=")
    d[k] = v
json.dump(d, open(path, "w"), indent=2)
PY
}

# ---- engines up ----------------------------------------------------------------
micropod_up() {
    for need in "$M" "$DOCKER"; do [ -x "$need" ] || { log "missing executable $need" && return 1; }; done
    local kg="$HOME/.micropod/hvf/known-good" payload
    [ -L "$kg" ] && payload="$HOME/.micropod/hvf/$(readlink "$kg")"
    for need in micropod-vmm Image mp-hvf-init.cpio tools/runner/start.sh; do
        [ -f "$payload/$need" ] || { log "payload '$payload' lacks $need" && return 1; }
    done
    [ -f "$DISK_FROM" ] || { log "missing OS disk image $DISK_FROM" && return 1; }
    if [ -e "$BASE" ] && [ ! -f "$BASE/$MARKER" ] && [ -n "$(ls -A "$BASE" 2>/dev/null)" ]; then
        log "$BASE exists and was not made by this harness (no $MARKER)" && return 1
    fi
    if [ -f "$MROOT/machine.json" ]; then log "stopping a throwaway machine an earlier run left in $MROOT" && "$M" machine stop >/dev/null 2>&1; fi
    remove_tree "$BASE"
    mkdir -p "$BASE" "$MROOT" "$BASE/ws" "$STAGE" "$BASE/tmp" && touch "$BASE/$MARKER" || return 1
    echo up >"$R/state/micropod.up"
    readlink "$HOME/.micropod/docker.sock" >"$R/state/rig-link-before" 2>/dev/null || echo absent >"$R/state/rig-link-before"
    cp -cR "$payload/." "$STAGE/payload/" 2>/dev/null || cp -R "$payload/." "$STAGE/payload/"
    chmod -R u+w "$STAGE/payload"
    local runner="$STAGE/payload/tools/runner"
    install -m 0644 "$REPO"/ci/runner/*.toml "$REPO"/ci/runner/*.conflist "$runner/" || return 1
    install -m 0755 "$REPO/ci/runner/start.sh" "$REPO/ci/runner/published-ports.sh" "$REPO/ci/runner/rootless.sh" "$runner/" || return 1
    install -m 0755 "$REPO/ci/runner/micropod-bridge" "$runner/cni/" || return 1
    (cd "$REPO/guest/runner" && env -u GOROOT GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath \
        -ldflags "-X main.engineCommit=$(git -C "$REPO" rev-parse HEAD)-tree" -o "$runner/bin/job" .) >"$R/logs/micropod-engine-build.log" 2>&1 ||
        { tail -20 "$R/logs/micropod-engine-build.log"; log "the engine did not build"; return 1; }
    "$M" machine install --vmm "$STAGE/payload/micropod-vmm" --kernel "$STAGE/payload/Image" --initrd "$STAGE/payload/mp-hvf-init.cpio" \
        --tools "$STAGE/payload/tools" --disk-from "$DISK_FROM" --cache-disk-size "${GATE_CACHE_DISK:-8g}" --cpus "$CPUS" --memory-mib "$MEM" \
        --workspace "$BASE/ws" >"$R/logs/micropod-install.log" 2>&1 || { cat "$R/logs/micropod-install.log"; return 1; }
    python3 - "$MROOT/machine.json" <<'PY' || return 1
import json, sys
config = json.load(open(sys.argv[1]))
config["osDiskFlush"] = "fsync"
json.dump(config, open(sys.argv[1], "w"), indent=2)
PY
    "$M" machine cache policy --default-trust untrusted --docker-socket any --default-limits none --privileged host >"$R/logs/micropod-policy.log" 2>&1 ||
        { cat "$R/logs/micropod-policy.log"; return 1; }
    "$M" machine start --timeout 300 >"$R/logs/micropod-start.log" 2>&1 || { tail -20 "$R/logs/micropod-start.log"; return 1; }
    for _ in $(seq 1 240); do curl -s -m 2 --unix-socket "$SOCK_MICROPOD" http://d/_ping 2>/dev/null | grep -q OK && break; sleep 0.5; done
    curl -s -m 5 --unix-socket "$SOCK_MICROPOD" http://d/version >"$R/state/micropod-version.json" || { log "the engine never answered"; return 1; }
    cp "$MROOT/machine.json" "$R/state/micropod-machine.json"
    state_json micropod "$SOCK_MICROPOD" "pid_match=$BASE" "policy_cli=$M"
}

orbstack_up() {
    command -v orbctl >/dev/null || { log "no orbctl" && return 1; }
    orbctl config show >"$R/state/orbstack-config-before.txt" 2>&1 || return 1
    orbctl status >"$R/state/orbstack-status-before.txt" 2>&1
    local cpu mem
    cpu="$(awk -F': ' '$1=="cpu"{print $2}' "$R/state/orbstack-config-before.txt")"
    mem="$(awk -F': ' '$1=="memory_mib"{print $2}' "$R/state/orbstack-config-before.txt")"
    [ -n "$cpu" ] && [ -n "$mem" ] || { log "cannot read OrbStack's cpu and memory_mib" && return 1; }
    printf '%s %s\n' "$cpu" "$mem" >"$R/state/orbstack-original"
    echo up >"$R/state/orbstack.up"
    wait_ping "$SOCK_ORBSTACK" 5 && dk "$SOCK_ORBSTACK" image ls --format '{{.ID}} {{.Repository}}:{{.Tag}}' | sort >"$R/state/orbstack-images-before"
    digest_refs "$SOCK_ORBSTACK" >"$R/state/orbstack-digest-refs-before"
    dk "$SOCK_ORBSTACK" network ls -q | sort >"$R/state/orbstack-networks-before"
    dk "$SOCK_ORBSTACK" volume ls -q | sort >"$R/state/orbstack-volumes-before"
    dk "$SOCK_ORBSTACK" ps -a --format '{{.ID}} {{.Names}} {{.Status}}' >"$R/state/orbstack-containers-before"
    orbctl config set cpu "$CPUS" && orbctl config set memory_mib "$MEM" || return 1
    log "orbstack: cpu $cpu -> $CPUS, memory_mib $mem -> $MEM; restarting"
    local w
    w=$(context_watch orbstack 120)
    orbctl stop >"$R/logs/orbstack-stop.log" 2>&1
    orbctl start >"$R/logs/orbstack-start.log" 2>&1 || { kill "$w" 2>/dev/null; cat "$R/logs/orbstack-start.log"; return 1; }
    wait_ping "$SOCK_ORBSTACK" 120 || { kill "$w" 2>/dev/null; log "OrbStack's socket did not answer"; return 1; }
    kill "$w" 2>/dev/null
    context_guard "orbstack start"
    state_json orbstack "$SOCK_ORBSTACK" "pid_match=OrbStack Helper"
}

desktop_up() {
    [ -d /Applications/Docker.app ] || { log "no /Applications/Docker.app" && return 1; }
    [ -f "$DD_SETTINGS" ] || { log "no $DD_SETTINGS" && return 1; }
    pgrep -f 'com.docker.backend' >/dev/null && { log "Docker Desktop is already running: not touching it" && return 1; }
    [ -f "$R/state/desktop-settings-store.json.orig" ] || cp -p "$DD_SETTINGS" "$R/state/desktop-settings-store.json.orig" || return 1
    shasum -a 256 "$DD_SETTINGS" | awk '{print $1}' >"$R/state/desktop-settings.sha256"
    echo up >"$R/state/desktop.up"
    python3 -I - "$DD_SETTINGS" "$CPUS" "$MEM" <<'PY' || return 1
import json, sys
path, cpus, mem = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
d = json.load(open(path))
d["Cpus"] = cpus
d["MemoryMiB"] = mem
json.dump(d, open(path, "w"), indent=2)
PY
    vz_pids >"$R/state/desktop-vz-before"
    local w
    w=$(context_watch desktop 400)
    log "desktop: Cpus and MemoryMiB set to $CPUS/$MEM; open -a Docker"
    open -a Docker || { kill "$w" 2>/dev/null; return 1; }
    if ! wait_ping "$SOCK_DESKTOP" 300; then
        kill "$w" 2>/dev/null
        log "Docker Desktop's socket did not answer in 300 s (a first-run, licence or sign-in dialog?)"
        return 1
    fi
    sleep 5
    kill "$w" 2>/dev/null
    context_guard "desktop start"
    vz_pids >"$R/state/desktop-vz-after"
    dk "$SOCK_DESKTOP" image ls --format '{{.ID}} {{.Repository}}:{{.Tag}}' | sort >"$R/state/desktop-images-before"
    digest_refs "$SOCK_DESKTOP" >"$R/state/desktop-digest-refs-before"
    dk "$SOCK_DESKTOP" network ls -q | sort >"$R/state/desktop-networks-before"
    dk "$SOCK_DESKTOP" volume ls -q | sort >"$R/state/desktop-volumes-before"
    dk "$SOCK_DESKTOP" ps -a --format '{{.ID}} {{.Names}} {{.Status}}' >"$R/state/desktop-containers-before"
    state_json desktop "$SOCK_DESKTOP" "pid_match=/Applications/Docker.app/" \
        "vz_pids=$(comm -13 <(tr ' ' '\n' <"$R/state/desktop-vz-before" | sort) <(tr ' ' '\n' <"$R/state/desktop-vz-after" | sort) | tr '\n' ' ')"
}

colima_up() {
    command -v colima >/dev/null || { log "no colima" && return 1; }
    colima list >"$R/state/colima-list-before.txt" 2>&1
    vz_pids >"$R/state/colima-vz-before"
    echo up >"$R/state/colima.up"
    local w
    w=$(context_watch colima 900)
    log "colima: start --profile $COLIMA_PROFILE --cpus $CPUS --memory $((MEM / 1024)) --vm-type vz --activate=false"
    colima start --profile "$COLIMA_PROFILE" --cpus "$CPUS" --memory "$((MEM / 1024))" --vm-type vz --runtime docker --activate=false \
        >"$R/logs/colima-start.log" 2>&1 || { kill "$w" 2>/dev/null; tail -20 "$R/logs/colima-start.log"; return 1; }
    kill "$w" 2>/dev/null
    context_guard "colima start"
    colima status --profile "$COLIMA_PROFILE" >"$R/state/colima-status.txt" 2>&1
    wait_ping "$SOCK_COLIMA" 60 || { log "Colima's socket $SOCK_COLIMA did not answer"; cat "$R/state/colima-status.txt"; return 1; }
    vz_pids >"$R/state/colima-vz-after"
    state_json colima "$SOCK_COLIMA" "pid_match=/.colima/" \
        "vz_pids=$(comm -13 <(tr ' ' '\n' <"$R/state/colima-vz-before" | sort) <(tr ' ' '\n' <"$R/state/colima-vz-after" | sort) | tr '\n' ' ')"
}

# ---- engines down ----------------------------------------------------------------
# Remove what this run added to an engine that outlives it (OrbStack, Docker
# Desktop): our containers, then networks, volumes and images not in the
# lists taken before.
scrub_added() { # ENGINE SOCKET
    local e=$1 s=$2
    wait_ping "$s" 10 || return 0
    dk "$s" ps -aq --filter label=io.x-k8s.kind.cluster | xargs -r -n 20 env DOCKER_HOST="unix://$s" "$DOCKER" rm -f -v >/dev/null 2>&1
    for c in $(dk "$s" ps -a --format '{{.Names}}' | grep -E '^kb'); do dk "$s" rm -f -v "$c" >/dev/null 2>&1; done
    comm -13 "$R/state/$e-networks-before" <(dk "$s" network ls -q | sort) | xargs -r env DOCKER_HOST="unix://$s" "$DOCKER" network rm >/dev/null 2>&1
    comm -13 "$R/state/$e-volumes-before" <(dk "$s" volume ls -q | sort) | xargs -r env DOCKER_HOST="unix://$s" "$DOCKER" volume rm >/dev/null 2>&1
    comm -13 <(awk '{print $1}' "$R/state/$e-images-before" | sort -u) <(dk "$s" image ls -q | sort -u) |
        xargs -r env DOCKER_HOST="unix://$s" "$DOCKER" image rm -f >"$R/logs/$e-image-rm.log" 2>&1
    # A pull can also put a new name on an image that was there before (one held
    # only by digest, say). Take such names off. dockerd drops an image's digest
    # references of the same repository along with its last name, so pull back,
    # by digest, any digest reference that was there before and is now gone.
    comm -13 <(awk '{print $2}' "$R/state/$e-images-before" | grep -v ':<none>$' | sort -u) \
        <(dk "$s" image ls --format '{{.Repository}}:{{.Tag}}' | grep -v ':<none>$' | sort -u) |
        xargs -r env DOCKER_HOST="unix://$s" "$DOCKER" image rm >>"$R/logs/$e-image-rm.log" 2>&1
    if [ -f "$R/state/$e-digest-refs-before" ]; then
        comm -23 "$R/state/$e-digest-refs-before" <(digest_refs "$s") | while read -r ref; do
            echo "pulling back $ref" >>"$R/logs/$e-image-rm.log"
            dk "$s" pull -q "$ref" >>"$R/logs/$e-image-rm.log" 2>&1
        done
    fi
    dk "$s" image ls --format '{{.ID}} {{.Repository}}:{{.Tag}}' | sort >"$R/state/$e-images-after"
    dk "$s" network ls -q | sort >"$R/state/$e-networks-after"
    dk "$s" volume ls -q | sort >"$R/state/$e-volumes-after"
    dk "$s" ps -a --format '{{.ID}} {{.Names}} {{.Status}}' >"$R/state/$e-containers-after"
}

micropod_down() {
    if [ -f "$MROOT/machine.json" ]; then
        "$M" machine logs -n 2000 >"$R/logs/micropod-console-tail.log" 2>&1
        [ -f "$MROOT/logs/supervisor.log" ] && tail -c 1000000 "$MROOT/logs/supervisor.log" >"$R/logs/micropod-supervisor.log"
        cp "$MROOT/logs/console.log" "$R/logs/micropod-console.log" 2>/dev/null
        "$M" machine stop >"$R/logs/micropod-stop.log" 2>&1
    fi
    [ -f "$BASE/$MARKER" ] && remove_tree "$BASE"
    log "micropod: throwaway machine stopped, $BASE $([ -e "$BASE" ] && echo 'STILL PRESENT' || echo removed); rig link ~/.micropod/docker.sock -> $(readlink "$HOME/.micropod/docker.sock" 2>/dev/null || echo absent) (before: $(cat "$R/state/rig-link-before" 2>/dev/null))"
    rm -f "$R/state/micropod.up"
}

orbstack_down() {
    local cpu mem
    read -r cpu mem <"$R/state/orbstack-original" || { log "no recorded OrbStack configuration"; return 1; }
    scrub_added orbstack "$SOCK_ORBSTACK"
    orbctl config set cpu "$cpu" && orbctl config set memory_mib "$mem"
    orbctl stop >"$R/logs/orbstack-final-stop.log" 2>&1
    orbctl start >"$R/logs/orbstack-final-start.log" 2>&1
    wait_ping "$SOCK_ORBSTACK" 120 || log "OrbStack's socket did not answer after the restore restart"
    context_guard "orbstack restore"
    orbctl config show >"$R/state/orbstack-config-after.txt" 2>&1
    orbctl status >"$R/state/orbstack-status-after.txt" 2>&1
    if diff "$R/state/orbstack-config-before.txt" "$R/state/orbstack-config-after.txt" >"$R/logs/orbstack-config.diff"; then
        log "orbstack: configuration back as recorded (cpu $cpu, memory_mib $mem), status $(cat "$R/state/orbstack-status-after.txt")"
    else
        log "orbstack: configuration DIFFERS from the recorded one: $(cat "$R/logs/orbstack-config.diff")"
    fi
    rm -f "$R/state/orbstack.up"
}

desktop_down() {
    scrub_added desktop "$SOCK_DESKTOP"
    osascript -e 'quit app "Docker"' >"$R/logs/desktop-quit.log" 2>&1
    local i=0
    while pgrep -f '/Applications/Docker.app/Contents/' >/dev/null && [ "$i" -lt 120 ]; do sleep 1 && i=$((i + 1)); done
    if pgrep -f '/Applications/Docker.app/Contents/' >/dev/null; then
        log "desktop: still running 120 s after quit; asking its processes to end"
        pgrep -fl '/Applications/Docker.app/Contents/' >>"$R/logs/desktop-quit.log"
        pkill -TERM -f '/Applications/Docker.app/Contents/'
        sleep 10
    fi
    cp -p "$R/state/desktop-settings-store.json.orig" "$DD_SETTINGS"
    if [ "$(shasum -a 256 "$DD_SETTINGS" | awk '{print $1}')" = "$(shasum -a 256 "$R/state/desktop-settings-store.json.orig" | awk '{print $1}')" ]; then
        log "desktop: quit ($(pgrep -f '/Applications/Docker.app/Contents/' >/dev/null && echo 'processes LEFT' || echo 'no process left')); settings-store.json restored byte for byte ($(shasum -a 256 "$DD_SETTINGS" | cut -c1-16))"
    else
        log "desktop: settings-store.json NOT restored"
    fi
    context_guard "desktop quit"
    rm -f "$R/state/desktop.up"
}

colima_down() {
    colima delete --profile "$COLIMA_PROFILE" --force >"$R/logs/colima-delete.log" 2>&1
    context_guard "colima delete"
    if env -u DOCKER_CONFIG "$DOCKER" context ls --format '{{.Name}}' 2>/dev/null | grep -qx "colima-$COLIMA_PROFILE"; then
        env -u DOCKER_CONFIG "$DOCKER" context rm "colima-$COLIMA_PROFILE" >>"$R/logs/colima-delete.log" 2>&1
    fi
    colima list >"$R/state/colima-list-after.txt" 2>&1
    log "colima: profile $COLIMA_PROFILE deleted; colima list: $(tr '\n' ' ' <"$R/state/colima-list-after.txt")"
    rm -f "$R/state/colima.up"
}

down_all() {
    for e in micropod orbstack desktop colima; do
        [ -f "$R/state/$e.up" ] || continue
        log "restoring $e"
        "${e}_down"
    done
    context_guard "end"
    log "current docker context: $(context_now) (before: $CONTEXT_BEFORE)"
}

# ---- preparation on an engine: images, the job image, the load image --------------
prepare() { # ENGINE
    local e=$1 s
    s="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["socket"])' "$R/state/$e.json")"
    log "$e: pulling $IMAGES"
    for image in $IMAGES; do
        dk "$s" pull -q "$image" >>"$R/logs/$e-pull.log" 2>&1 || { log "$e: cannot pull $image: $(tail -1 "$R/logs/$e-pull.log")"; return 1; }
    done
    dk "$s" build -t kindbench-job:1 "$R/state/job-image" >"$R/logs/$e-job-image.log" 2>&1 || { log "$e: the job image did not build: $(tail -3 "$R/logs/$e-job-image.log")"; return 1; }
    dk "$s" build -t kindbench-load:1 "$R/state/load-image" >"$R/logs/$e-load-image.log" 2>&1 || { log "$e: the load image did not build: $(tail -3 "$R/logs/$e-load-image.log")"; return 1; }
    log "$e: prepared"
}

# The job image's context (as nested.sh's job image: docker:28-cli with curl,
# kind and kubectl linux/arm64 checked against their published sha256) and
# the load image's (python:3.13-slim and 64 MiB of seeded pseudo-random
# bytes: the same bytes on every engine, not compressible).
contexts() {
    local j="$R/state/job-image" l="$R/state/load-image"
    mkdir -p "$TOOLS" "$j" "$l" || return 1
    fetch() { # NAME URL SHA-URL
        local f="$TOOLS/$1" sum
        if [ ! -f "$f" ]; then curl -fsSL -o "$f.part" "$2" && mv "$f.part" "$f" || { rm -f "$f.part"; return 1; }; fi
        sum="$(curl -fsSL "$3" | awk '{print $1}')"
        [ -n "$sum" ] && [ "$(shasum -a 256 "$f" | awk '{print $1}')" = "$sum" ] || return 1
        install -m 0755 "$f" "$j/${1%%-*}"
        printf '%s %s\n' "$sum" "$1" >>"$R/state/tools.sha256"
    }
    : >"$R/state/tools.sha256"
    fetch "kind-$KIND_VERSION-linux-arm64" "https://github.com/kubernetes-sigs/kind/releases/download/$KIND_VERSION/kind-linux-arm64" \
        "https://github.com/kubernetes-sigs/kind/releases/download/$KIND_VERSION/kind-linux-arm64.sha256sum" || { log "cannot fetch kind"; return 1; }
    fetch "kubectl-$KUBECTL_VERSION-linux-arm64" "https://dl.k8s.io/release/$KUBECTL_VERSION/bin/linux/arm64/kubectl" \
        "https://dl.k8s.io/release/$KUBECTL_VERSION/bin/linux/arm64/kubectl.sha256" || { log "cannot fetch kubectl"; return 1; }
    cp "$LIB/job-kind.sh" "$LIB/neighbour.sh" "$j/"
    printf 'FROM docker:28-cli\nRUN apk add --no-cache curl\nCOPY kind kubectl /usr/local/bin/\nCOPY job-kind.sh neighbour.sh /bench/\n' >"$j/Dockerfile"
    [ -f "$l/blob.bin" ] || python3 -c 'import random,sys; open(sys.argv[1],"wb").write(random.Random(20261202).randbytes(64 << 20))' "$l/blob.bin"
    printf 'FROM python:3.13-slim\nCOPY blob.bin /opt/kindbench/blob.bin\n' >"$l/Dockerfile"
    shasum -a 256 "$l/blob.bin" >"$R/state/load-blob.sha256"
}

up_all() {
    contexts || return 1
    for e in ${ENGINES//,/ }; do
        log "bringing up $e"
        if ! "${e}_up"; then
            log "$e: did not come up; skipped (see logs)"
            echo "$e did not come up" >>"$R/state/skipped"
            continue
        fi
        context_guard "$e up"
        prepare "$e" || { echo "$e preparation failed" >>"$R/state/skipped"; continue; }
        echo "$e" >>"$R/state/ready"
    done
    # A tar for the nested docker load (D), saved once, the same bytes for every engine.
    if [ ! -f "$R/state/alpine-3.20.tar" ]; then
        first="$(head -1 "$R/state/ready" 2>/dev/null)"
        [ -n "$first" ] && dk "$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["socket"])' "$R/state/$first.json")" \
            save alpine:3.20 -o "$R/state/alpine-3.20.tar" && shasum -a 256 "$R/state/alpine-3.20.tar" >"$R/state/alpine-3.20.tar.sha256"
    fi
    python3 -I "$LIB/driver.py" facts || log "facts failed"
}

measure() {
    [ -s "$R/state/ready" ] || { log "no engine is ready (run --phase up first)"; return 2; }
    local ready
    ready="$(for e in ${ENGINES//,/ }; do grep -qx "$e" "$R/state/ready" && printf '%s,' "$e"; done)"
    python3 -I "$LIB/driver.py" measure --engines "${ready%,}" --scenarios "$SCENARIOS" --rounds "$ROUNDS"
}

on_exit() {
    local rc=$?
    set +e
    case $PHASE in
    all) down_all ;;
    up) [ "$rc" = 0 ] || down_all ;;
    esac
    context_guard "exit"
    log "receipt: $R"
    exit "$rc"
}
trap on_exit EXIT
trap 'exit 130' INT TERM HUP

log "receipt $R; phase $PHASE; engines $ENGINES; scenarios $SCENARIOS; rounds $ROUNDS; $CPUS CPUs, $MEM MiB; context $CONTEXT_BEFORE"
rc=0
case $PHASE in
up) up_all || rc=2 ;;
measure) measure || rc=$? ;;
down) down_all ;;
all) { up_all && measure; } || rc=$? ;;
report) ;;
esac
python3 -I "$LIB/driver.py" summary >/dev/null 2>&1
if [ -n "$REPORT" ]; then
    mkdir -p "$(dirname "$REPORT")" && python3 -I "$LIB/driver.py" report "$REPORT" && log "report: $REPORT" || { log "report: could not write $REPORT" && rc=2; }
fi
exit "$rc"
