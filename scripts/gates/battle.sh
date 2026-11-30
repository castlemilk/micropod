#!/bin/bash
# scripts/gates/battle.sh — the engine under what a busy shared CI rig does to
# it, and under what goes wrong on one: a throwaway hvf machine made from a
# given payload, jobs simulated as job families through the machine's socket
# (scripts/gates/battle/jobs.py), a 1 Hz sampler, and explicit pass/fail
# criteria per scenario, with a receipt.
#
#   scripts/gates/battle.sh [--payload DIR] [--only LIST] [--quick] [--soak DURATION]
#                           [--cpus N] [--memory-mib N] [--cache-disk SIZE]
#                           [--receipt-dir DIR] [--keep] [--no-guest-agent] [--help]
#
# Scenarios (--only takes their names, comma-separated; default all but soak):
#   burst      16, 32 and 64 job families at once (pull, a job network and a
#              service, a Go build and a pnpm install with the dependency
#              caches, a client of the service, the family's prune): no start
#              error, engine 5xx 0, runtime_failures 0, start p95 within its
#              bound, nothing of the families left, engine/containerd fds and
#              engine RSS back to their baseline, no shim left
#   restart    `micropod update hvf stage` + `apply --force` of the same
#              payload with jobs in flight: their containers end exited (none
#              running, none created), images, layers, the check volume and
#              the module store hash the same, the engine back within its
#              bound, only units being written discarded, a reader builds
#   vmmkill    kill -9 of this root's VMM (proven by its command line) right
#              after acknowledged creates, with jobs in flight: the supervisor
#              relaunches it within its bound, restartCount +1, every
#              acknowledged record present in the state the API answered
#   diskfull   the cache disk filled by a trusted writer that keeps running,
#              then the OS disk by a volume: the engine's own cache janitor
#              (no prune asked for) runs within its bound, names the writer
#              as holding the space and evicts no other project's store while
#              it runs; within its bound of the writer's exit it evicts the
#              filler (the disk back to its reserve, the stores under the
#              budget, the eviction in evictions.recent and counted by
#              reason), and nothing else; a prune to maxBytes finds the
#              policy met; retained pulls released when the OS disk runs
#              short, new work refused with an error that names the disk, no
#              pod or shim left by a refused start, the engine answering
#              throughout, and everything working and whole once the space is
#              back
#   memory     a container over its limit is OOM-killed (OOMKilled true); the
#              reclaim-thrash reproducer (battle/thrash, commit 419f721a2) is
#              killed by the pressure rule within its window, the reason in
#              State.Error, memory_pressure_kills_total +1, a neighbour's
#              latency within its bound; a cold `go build -a std cmd` at its
#              limit is not killed
#   stats      stats of a created, running, exited and removed container
#              answer 200/200/200/404; docker inspect (no --type) of a name
#              the engine does not hold says "No such object"; a stream
#              across the exit ends cleanly; no 5xx while short containers
#              are polled every 100 ms
#   pulls      one new image pulled by 32 families at once and a mix of four
#              (one linux/amd64) by 16: none fails, the bytes the VMM received
#              within a margin of the images' compressed size (each blob
#              fetched once), no retention error; the pull the pruned
#              families left behind is reused by the next family (no blob
#              fetched again); creates of an image beside other families'
#              prunes of their names for it never fail
#   trust      an untrusted job on its own Docker socket (dockerSocket: any)
#              neither lists, inspects nor removes a trusted family's
#              containers, image names, volumes, nor reaches /micropod/*; an
#              untrusted container's writes into a cache view never reach the
#              store; a container dialling the Mac's own addresses is refused
#              and the VMM counts it
#   cachecrash a Go module download killed mid-write (the container, then the
#              VMM): the next reader builds (a good copy or a clean miss),
#              recovery discards only units being written; and, without
#              --quick, the sealed Go store's seed killed mid-run: the store's
#              hash is a published generation's and a reader builds
#   soak       (--soak DURATION) mixed bursts until the time is up: engine and
#              containerd fds, engine and shim RSS, containerd's snapshot
#              count and the VMM's host footprint flat (bounds in
#              battle/driver.py BOUNDS), no family, container, network or
#              volume left
#
# Every bound is in battle/driver.py BOUNDS and in result.json.
#
# --payload        a payload directory (micropod-vmm, Image, mp-hvf-init.cpio,
#                  tools/); default: the rig's known-good payload, cloned
#                  (read only)
# --quick          lighter work per scenario (minutes, not an hour): one round
#                  per burst size, one kill, no sealed-seed crash
# --soak DURATION  run the soak for DURATION (90s, 30m, 1h); adds soak to
#                  the scenarios
# --cpus, --memory-mib, --cache-disk
#                  the throwaway's size (default 6, 12288, 32g); the OS disk is
#                  an APFS clone of GATE_DISK_FROM (32 GiB)
# --keep           leave the throwaway root (stopped) for inspection
# --no-guest-agent do not add the throwaway-only guest agent
#                  (battle/guest-agent.sh) to the payload's start.sh; the
#                  checks that need it (snapshot count, kernel log) are then
#                  recorded as not measured
#
# Environment: GATE_ROOT (/tmp/mpg-bt, a plain directory under /tmp, removed
# at exit only when it carries this harness's marker), GATE_MICROPOD (the CLI:
# .build/debug/micropod, else ~/.local/bin/micropod), GATE_DISK_FROM
# (~/.micropod/ci/worker.ext4), GATE_REGISTRY (mirror.gcr.io/library: images
# come from Google's Docker Hub mirror, so the gate spends none of the Mac's
# anonymous Docker Hub pulls the rig needs), GATE_API_PORT (19470),
# GATE_SHIM_PORT (19471), GATE_MAX_LOAD (40: a scenario waits while the Mac's
# 1-minute load is above it).
#
# Receipt: ~/.micropod/gates/battle/<UTC time>/ (result.json, summary.txt,
# checks.tsv, metrics.tsv, samples.tsv, phases.tsv, versions.txt, logs/,
# evidence/).
#
# Safety: one throwaway machine under GATE_ROOT with MICROPOD_LINK_DOCKER_SOCK=0
# and its own MICROPOD_API_SOCK, API and shim ports. Only this root's VMM (its
# binary and its disk in the root, checked against the root before every
# signal) is ever signalled; the machine is stopped and the root removed at
# exit. The rig (~/.micropod/hvf, ~/.micropod/docker.sock,
# ~/.micropod/api.sock, port 45454) is never started, stopped, updated,
# repointed or written.
#
# Exit status: 0 every check passed, 1 a check failed, 2 the gate could not run.
set -o pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
GATE="$HERE/battle"
REPO="$(cd "$HERE/../.." && pwd)"
PAYLOAD_SRC=""
ONLY=""
QUICK=0
SOAK=""
CPUS=6
MEM=12288
CACHE_DISK=32g
KEEP=0
AGENT=1
TS="$(date -u +%Y%m%dT%H%M%SZ)"
R="$HOME/.micropod/gates/battle/$TS"
ALL="stats,pulls,trust,burst,memory,cachecrash,vmmkill,restart,diskfull"

usage() { sed -n '2,/^set -o pipefail/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//'; }
while [ "$#" -gt 0 ]; do
    case $1 in
    --payload) PAYLOAD_SRC=$2 && shift ;;
    --only) ONLY=$2 && shift ;;
    --quick) QUICK=1 ;;
    --soak) SOAK=$2 && shift ;;
    --cpus) CPUS=$2 && shift ;;
    --memory-mib) MEM=$2 && shift ;;
    --cache-disk) CACHE_DISK=$2 && shift ;;
    --receipt-dir) R=$2 && shift ;;
    --keep) KEEP=1 ;;
    --no-guest-agent) AGENT=0 ;;
    -h | --help) usage && exit 0 ;;
    *) echo "unknown argument $1 (see --help)" >&2 && exit 2 ;;
    esac
    shift
done
case "$CPUS$MEM" in *[!0-9]*) echo "--cpus and --memory-mib must be numbers" >&2 && exit 2 ;; esac
case "$CACHE_DISK" in [0-9]*g) ;; *) echo "--cache-disk must be a size like 32g" >&2 && exit 2 ;; esac
if [ -n "$SOAK" ]; then
    case "$SOAK" in [0-9]*s | [0-9]*m | [0-9]*h) ;; *) echo "--soak takes a duration like 90s, 30m or 1h" >&2 && exit 2 ;; esac
fi
SCENARIOS="${ONLY:-$ALL}"
[ -n "$SOAK" ] && case ",$SCENARIOS," in *,soak,*) ;; *) SCENARIOS="$SCENARIOS,soak" ;; esac
[ -n "$ONLY" ] && [ -n "$SOAK" ] && case ",$ONLY," in *,soak,*) SCENARIOS="$ONLY" ;; esac
for s in ${SCENARIOS//,/ }; do
    case ",$ALL,soak," in *,"$s",*) ;; *) echo "unknown scenario '$s' (one of $ALL,soak)" >&2 && exit 2 ;; esac
done
case ",$SCENARIOS," in *,soak,*) [ -n "$SOAK" ] || { echo "soak needs --soak DURATION" >&2 && exit 2; } ;; esac

BASE="${GATE_ROOT:-/tmp/mpg-bt}"
case "$BASE" in
*/ | *//* | */./* | */. | */../* | */..) echo "GATE_ROOT must be a plain directory under /tmp" >&2 && exit 2 ;;
/tmp/?* | /private/tmp/?*) ;;
*) echo "GATE_ROOT must be a throwaway directory under /tmp (got '$BASE')" >&2 && exit 2 ;;
esac
MARKER=.micropod-gate-battle
if [ -e "$BASE" ] && [ ! -f "$BASE/$MARKER" ] && [ -n "$(ls -A "$BASE" 2>/dev/null)" ]; then
    echo "$BASE exists and was not made by this harness (no $MARKER)" >&2
    exit 2
fi
MROOT="$BASE/m"
WS="$BASE/ws"
STAGE="$BASE/stage"
TMPD="$BASE/tmp"
SOCK="$MROOT/run/docker.sock"
if [ -n "${GATE_MICROPOD:-}" ]; then M=$GATE_MICROPOD
elif [ -x "$REPO/.build/debug/micropod" ]; then M="$REPO/.build/debug/micropod"
else M="$HOME/.local/bin/micropod"; fi
DISK_FROM="${GATE_DISK_FROM:-$HOME/.micropod/ci/worker.ext4}"
if [ -n "${GATE_DOCKER:-}" ]; then DOCKER=$GATE_DOCKER; elif [ -x /opt/homebrew/bin/docker ]; then DOCKER=/opt/homebrew/bin/docker; else DOCKER="$(command -v docker)"; fi
REGISTRY="${GATE_REGISTRY:-mirror.gcr.io/library}"
RUN="b$(date +%s | tail -c 7)"

if [ -z "$PAYLOAD_SRC" ]; then
    KG="$HOME/.micropod/hvf/known-good"
    [ -L "$KG" ] && PAYLOAD_SRC="$HOME/.micropod/hvf/$(readlink "$KG")"
fi
PAYLOAD_SRC="$(cd "$PAYLOAD_SRC" 2>/dev/null && pwd)"
for need in "$M" "$DOCKER"; do [ -x "$need" ] || { echo "missing executable $need" >&2 && exit 2; }; done
for need in micropod-vmm Image mp-hvf-init.cpio tools/runner/start.sh; do
    [ -f "$PAYLOAD_SRC/$need" ] || { echo "payload '$PAYLOAD_SRC' lacks $need (pass --payload)" >&2 && exit 2; }
done
[ -f "$DISK_FROM" ] || { echo "missing OS disk image $DISK_FROM" >&2 && exit 2; }
command -v go >/dev/null || { echo "go is needed to build battle/thrash for linux/arm64" >&2 && exit 2; }
# Other throwaway machines on this Mac (other gates, other people's work) are
# not this gate's to stop; they are named in the receipt, and the load guard
# (GATE_MAX_LOAD) paces the scenarios.
OTHERS=$(pgrep -fl 'micropod-vmm' 2>/dev/null | grep -E ' --disk /(private/)?tmp/' | grep -v -- "--disk $MROOT/" | grep -v -- "--disk /private$MROOT/" | awk '{print $1, $2}')

mkdir -p "$R/logs" "$R/evidence" || exit 2
R="$(cd "$R" && pwd)"
: >"$R/checks.tsv"
: >"$R/metrics.tsv"
exec > >(tee -a "$R/logs/harness.log") 2>&1
log() { printf '%s battle: %s\n' "$(date +%H:%M:%S)" "$*"; }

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
unset MICROPOD_DEFAULT_RUNTIME DOCKER_CONTEXT BUILDX_BUILDER DOCKER_BUILDKIT
export DOCKER_HOST="unix://$SOCK"
export DOCKER_CONFIG="$TMPD/docker"
RIG_LINK_BEFORE="$(readlink "$HOME/.micropod/docker.sock" 2>/dev/null || echo absent)"
RIG_VMM_BEFORE="$(python3 -c 'import json,os; print(json.load(open(os.path.expanduser("~/.micropod/hvf/run/state.json"))).get("vmmPID"))' 2>/dev/null)"

# mp: the micropod CLI, only ever on this throwaway root.
mp() {
    [ "$MICROPOD_HVF_ROOT" = "$MROOT" ] && [ "$MROOT" = "$BASE/m" ] || { echo "refusing: MICROPOD_HVF_ROOT is '$MICROPOD_HVF_ROOT'" >&2 && return 99; }
    "$M" "$@"
}
remove_tree() { [ ! -e "$1" ] || { chmod -R u+w "$1" 2>/dev/null; rm -rf "$1"; }; }
own_vmm_pids() { # micropod-vmm processes whose disk is in this root
    pgrep -f 'micropod-vmm' 2>/dev/null | while read -r p; do
        cmd=$(ps -o command= -p "$p" 2>/dev/null)
        case "$cmd" in "$MROOT"/*micropod-vmm\ *--disk\ "$MROOT"/* | /private"$MROOT"/*micropod-vmm\ *--disk\ /private"$MROOT"/*) echo "$p" ;; esac
    done
}
ABORTED=""
SAMPLER=""
cleanup() {
    local rc=$?
    set +e
    [ -n "$ABORTED" ] || [ "$rc" -le 1 ] || ABORTED="interrupted (exit $rc)"
    [ -n "$SAMPLER" ] && kill "$SAMPLER" 2>/dev/null
    [ -n "${LISTENER:-}" ] && kill "$LISTENER" 2>/dev/null
    if [ -f "$MROOT/machine.json" ]; then
        mp machine logs -n 600 >"$R/logs/console-tail.log" 2>&1
        for f in supervisor.log console.log incidents.log; do [ -f "$MROOT/logs/$f" ] && tail -c 8000000 "$MROOT/logs/$f" >"$R/logs/$f"; done
        cp "$MROOT/machine.json" "$R/logs/machine.json" 2>/dev/null
        mp machine stop >"$R/logs/final-stop.log" 2>&1
    fi
    for p in $(own_vmm_pids); do log "stopping a VMM of this root left running: pid $p"; kill "$p"; sleep 2; kill -9 "$p" 2>/dev/null; done
    [ -f "$R/result.json" ] || python3 -I "$GATE/driver.py" --summarize-only "$R" "${ABORTED:-the driver wrote no result}"
    log "rig: ~/.micropod/docker.sock -> $(readlink "$HOME/.micropod/docker.sock" 2>/dev/null || echo absent) (before: $RIG_LINK_BEFORE); rig VMM pid $(python3 -c 'import json,os; print(json.load(open(os.path.expanduser("~/.micropod/hvf/run/state.json"))).get("vmmPID"))' 2>/dev/null) (before: $RIG_VMM_BEFORE)"
    if [ "$KEEP" != 1 ] && [ -f "$BASE/$MARKER" ]; then remove_tree "$BASE"; fi
    log "receipt: $R/result.json"
    [ -f "$R/summary.txt" ] && cat "$R/summary.txt"
    if [ -n "$ABORTED" ]; then exit 2; fi
    if python3 -c "import json,sys; sys.exit(0 if json.load(open(sys.argv[1]))['verdict'] == 'pass' else 1)" "$R/result.json"; then exit 0; fi
    exit 1
}
trap cleanup EXIT
trap 'exit 130' INT TERM
abort() { ABORTED=$1 && log "ABORT: $1" && exit 2; }

log "receipt $R"
log "throwaway root $BASE; $CPUS vCPU, $MEM MiB, cache disk $CACHE_DISK; scenarios $SCENARIOS; quick $QUICK; soak ${SOAK:-none}; payload $PAYLOAD_SRC; CLI $M"
mp machine stop >/dev/null 2>&1
for p in $(own_vmm_pids); do kill "$p"; done
remove_tree "$BASE"
{ mkdir -p "$BASE" "$MROOT" "$WS/bin" "$STAGE" "$TMPD/docker" && touch "$BASE/$MARKER"; } || abort "cannot create $BASE"
echo '{}' >"$DOCKER_CONFIG/config.json"
cp -cR "$PAYLOAD_SRC/." "$STAGE/payload/" 2>/dev/null || cp -R "$PAYLOAD_SRC/." "$STAGE/payload/"
chmod -R u+w "$STAGE/payload"
WS_REAL="$(cd "$WS" && pwd -P)"
if [ "$AGENT" = 1 ]; then
    sed "s#@WORKSPACE@#$WS_REAL#g" "$GATE/guest-agent.sh" >"$STAGE/payload/tools/runner/battle-agent.sh" && chmod 0755 "$STAGE/payload/tools/runner/battle-agent.sh"
    python3 - "$STAGE/payload/tools/runner/start.sh" <<'PY' || abort "cannot add the guest agent to start.sh"
import sys
p = sys.argv[1]
s = open(p).read()
k = 'step="starting containerd and the engine"\n'
assert k in s, "start.sh has no engine step to hook"
s = s.replace(k, k + '[ -x "$tools/runner/battle-agent.sh" ] && { "$tools/runner/battle-agent.sh" </dev/null >/dev/null 2>&1 & }\n', 1)
open(p, "w").write(s)
PY
fi
(cd "$GATE/thrash" && env GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -o "$WS/bin/thrash" .) >"$R/logs/thrash-build.log" 2>&1 || abort "battle/thrash did not build"
{
    echo "harness_rev=$(git -C "$REPO" rev-parse HEAD 2>/dev/null)"
    echo "harness_dirty=$(git -C "$REPO" status --porcelain -- scripts/gates 2>/dev/null | wc -l | tr -d ' ')"
    echo "payload_src=$PAYLOAD_SRC"
    for f in micropod-vmm Image mp-hvf-init.cpio tools/runner/bin/job; do
        echo "payload_sha256.$f=$(shasum -a 256 "$PAYLOAD_SRC/$f" 2>/dev/null | cut -d' ' -f1)"
    done
    echo "payload_manifest=$(cat "$PAYLOAD_SRC/tools/runner/manifest.json" 2>/dev/null)"
    echo "guest_agent=$AGENT (start.sh of the throwaway's clone only)"
    echo "cli=$M sha256 $(shasum -a 256 "$M" | cut -d' ' -f1)"
    echo "cpus=$CPUS"
    echo "memory_mib=$MEM"
    echo "cache_disk=$CACHE_DISK"
    echo "os_disk_from=$DISK_FROM"
    echo "registry=$REGISTRY"
    echo "scenarios=$SCENARIOS"
    echo "quick=$QUICK"
    echo "soak=$SOAK"
    echo "host=$(sysctl -n machdep.cpu.brand_string 2>/dev/null), $(sysctl -n hw.ncpu 2>/dev/null) CPUs, $(($(sysctl -n hw.memsize 2>/dev/null) >> 30)) GiB"
    echo "mac_load_at_start=$(sysctl -n vm.loadavg)"
    echo "other_throwaway_vmms=$(echo "$OTHERS" | tr '\n' ';')"
    echo "run=$RUN"
} >"$R/versions.txt"
mp machine install --vmm "$STAGE/payload/micropod-vmm" --kernel "$STAGE/payload/Image" --initrd "$STAGE/payload/mp-hvf-init.cpio" \
    --tools "$STAGE/payload/tools" --disk-from "$DISK_FROM" --cache-disk-size "$CACHE_DISK" --cpus "$CPUS" --memory-mib "$MEM" --workspace "$WS" >"$R/logs/install.log" 2>&1 ||
    { cat "$R/logs/install.log"; abort "machine install failed"; }
# As the rig runs (~/.micropod/hvf/machine.json): OS disk flushes fsync, the
# Mac's addresses refused, image names per family, a cache budget.
python3 - "$MROOT/machine.json" "$CACHE_DISK" <<'PY' || abort "cannot write the throwaway's machine.json"
import json, sys
p, size = sys.argv[1], int(sys.argv[2].rstrip("g")) << 30
c = json.load(open(p))
c["osDiskFlush"] = "fsync"
c["hostReach"] = "refuse"
cache = c.setdefault("cache", {})
cache["imageNames"] = "family"
cache["maxBytes"] = int(size * 0.85)
cache["maxAgeDays"] = 30
json.dump(c, open(p, "w"), indent=2)
PY
mp machine cache policy --default-trust untrusted --docker-socket any --default-limits none >"$R/logs/policy.log" 2>&1 || { cat "$R/logs/policy.log"; abort "the policy was refused"; }
mp machine start --timeout 300 >"$R/logs/machine-start.log" 2>&1 || { tail -20 "$R/logs/machine-start.log"; abort "machine start failed"; }
for _ in $(seq 1 240); do curl -s -m 2 --unix-socket "$SOCK" http://d/_ping 2>/dev/null | grep -q OK && break; sleep 0.5; done
curl -s -m 5 --unix-socket "$SOCK" http://d/version >"$R/evidence/version.json" || abort "the engine never answered"
echo "engine_commit=$(python3 -c "import json,sys; print(json.load(open(sys.argv[1])).get('GitCommit'))" "$R/evidence/version.json")" >>"$R/versions.txt"
log "pulling the job images on the machine's socket (from $REGISTRY)"
for img in alpine:3.20 golang:1.25-alpine node:22-alpine redis:7-alpine docker:27-cli; do
    pulled=0
    for _ in 1 2 3; do "$DOCKER" pull -q "$REGISTRY/$img" >>"$R/logs/pull.log" 2>&1 && pulled=1 && break; sleep 5; done
    [ "$pulled" = 1 ] || abort "cannot pull $REGISTRY/$img"
done
python3 -I "$GATE/sampler.py" "$MROOT" >"$R/samples.tsv" 2>"$R/logs/sampler.err" &
SAMPLER=$!
GATE_DOCKER_BIN="$DOCKER" GATE_REGISTRY="$REGISTRY" GATE_PAYLOAD="$STAGE/payload" GATE_CLI="$M" GATE_QUICK="$QUICK" GATE_SOAK="$SOAK" \
    python3 -I "$GATE/driver.py" "$MROOT" "$R" "$RUN" "$WS" "$SCENARIOS"
rc=$?
[ "$rc" -le 1 ] || abort "the driver could not run the scenarios (exit $rc)"
kill "$SAMPLER" 2>/dev/null
SAMPLER=""
