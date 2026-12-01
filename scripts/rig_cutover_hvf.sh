#!/usr/bin/env bash
# rig_cutover_hvf.sh — move a desktop Apple-runtime Micropod host onto the
# HVF machine (the runtime a shared-engine rig runs), or back. Micropod's side
# only: pausing, re-wiring and resuming Cuttlefish are the operator's steps in
# docs/rig-cutover.md, as is upgrading the app first (cuttle micropod upgrade).
#
# convert and rollback print their commands and change nothing unless
# --execute is given; with it they stop at the first failure. preflight and
# verify only read (verify runs one throwaway container on each socket).
# Everything run is logged to ~/.micropod/cutover/<UTC time>-<phase>.log.
# The Apple runtime's store (~/Library/Application Support/com.apple.container)
# is never touched: rollback is switching back.
#
# Usage:
#   scripts/rig_cutover_hvf.sh preflight [--expect-version X.Y.Z] [sizes]
#   scripts/rig_cutover_hvf.sh convert   [--execute] [sizes]
#   scripts/rig_cutover_hvf.sh verify    [--image IMAGE]
#   scripts/rig_cutover_hvf.sh rollback  [--execute]
#   sizes: [--cpus N] [--memory-mib N] [--os-disk 128g] [--cache-disk 64g]
#
# Environment: MICROPOD (micropod CLI, default `micropod`), APP (default
# /Applications/Micropod.app), DOCKER (default `docker`).
set -euo pipefail

PHASE="${1:-}"
[ $# -gt 0 ] && shift
EXECUTE=0
EXPECT=""
CPUS=12
MEMORY=32768
OS_DISK=128g
CACHE_DISK=64g
IMAGE=docker.io/library/alpine:3.20
MICROPOD="${MICROPOD:-micropod}"
DOCKER="${DOCKER:-docker}"
APP="${APP:-/Applications/Micropod.app}"
HVF_SOCK="$HOME/.micropod/hvf/run/docker.sock"
SHIM_SOCK="$HOME/.micropod/docker.sock"

while [ $# -gt 0 ]; do
    case "$1" in
        --execute) EXECUTE=1; shift ;;
        --expect-version) EXPECT="$2"; shift 2 ;;
        --cpus) CPUS="$2"; shift 2 ;;
        --memory-mib) MEMORY="$2"; shift 2 ;;
        --os-disk) OS_DISK="$2"; shift 2 ;;
        --cache-disk) CACHE_DISK="$2"; shift 2 ;;
        --image) IMAGE="$2"; shift 2 ;;
        *) echo "!! unknown option: $1" >&2; exit 2 ;;
    esac
done
case "$PHASE" in
    preflight | convert | verify | rollback) ;;
    -h | --help | "") sed -n '2,24p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "!! unknown phase '$PHASE' (preflight, convert, verify, rollback)" >&2; exit 2 ;;
esac
[[ "$CPUS" =~ ^[1-9][0-9]*$ && "$MEMORY" =~ ^[1-9][0-9]*$ ]] || { echo "!! --cpus and --memory-mib are whole numbers" >&2; exit 2; }
[[ "$OS_DISK" =~ ^[1-9][0-9]*g$ && "$CACHE_DISK" =~ ^[1-9][0-9]*g$ ]] || { echo "!! disk sizes look like 128g" >&2; exit 2; }

LOG_DIR="$HOME/.micropod/cutover"
mkdir -p "$LOG_DIR"
LOG="$LOG_DIR/$(date -u +%Y%m%dT%H%M%SZ)-$PHASE.log"
note() { printf '%s\n' "$*" | tee -a "$LOG"; }

# A step that changes the host: printed always, run only with --execute.
step() {
    note "+ $*"
    [ "$EXECUTE" -eq 1 ] || return 0
    "$@" >>"$LOG" 2>&1 || { note "!! failed: $* (log: $LOG)"; exit 1; }
}

# A step that only reads: always run, its output shown.
look() {
    note "\$ $*"
    "$@" 2>&1 | tee -a "$LOG"
}

# Waits for a Docker API on a socket (the machine boots under launchd).
wait_for_docker() {
    local socket="$1" seconds="$2"
    note "+ wait up to ${seconds}s for the Docker API on $socket"
    [ "$EXECUTE" -eq 1 ] || return 0
    local deadline=$(($(date +%s) + seconds))
    until "$DOCKER" -H "unix://$socket" version >>"$LOG" 2>&1; do
        [ "$(date +%s)" -lt "$deadline" ] || { note "!! no Docker API on $socket after ${seconds}s"; exit 1; }
        sleep 3
    done
}

# Quits the app without the rig upgrade's helper and opens it again, so its
# agents (the Docker shim among them) follow the runtime switch. Refused while
# Sparkle holds a staged update, which would install on quit.
restart_app() {
    if [ "$EXECUTE" -eq 1 ] && "$MICROPOD" update status --json 2>/dev/null | grep -q '"readyToInstall" *: *true'; then
        note "!! the app has an update staged for installation on quit; finish or recover it first"
        exit 1
    fi
    step osascript -e 'tell application id "com.skunkworq.micropod" to quit'
    if [ "$EXECUTE" -eq 1 ]; then sleep "${CUTOVER_QUIT_WAIT:-5}"; fi
    step open -g "$APP"
}

zstd_path() {
    if [ -n "${MICROPOD_ZSTD:-}" ] && [ -x "$MICROPOD_ZSTD" ]; then echo "$MICROPOD_ZSTD"; return; fi
    command -v zstd 2>/dev/null && return
    for candidate in /opt/homebrew/bin/zstd /usr/local/bin/zstd; do
        [ -x "$candidate" ] && { echo "$candidate"; return; }
    done
    return 1
}

note "== rig_cutover_hvf $PHASE ($([ "$EXECUTE" -eq 1 ] && echo executing || echo dry run)) on $(hostname -s) — log $LOG"

case "$PHASE" in
preflight)
    failures=()
    look "$MICROPOD" version || failures+=("the micropod CLI does not run")
    if [ -n "$EXPECT" ] && ! "$MICROPOD" version 2>/dev/null | grep -q "$EXPECT"; then
        failures+=("micropod is not $EXPECT: upgrade the app first (cuttle micropod upgrade --version $EXPECT --yes)")
    fi
    codesign --verify --strict "$APP" >>"$LOG" 2>&1 || failures+=("$APP does not pass codesign --verify --strict")
    zstd_path >/dev/null || failures+=("zstd is not installed: the bundled base disk is .zst (brew install zstd, or MICROPOD_ZSTD=<path>)")
    free_gb=$(($(df -k "$HOME" | awk 'NR==2 {print $4}') / 1048576))
    note "free space under $HOME: ${free_gb} GiB"
    [ "$free_gb" -ge 40 ] || failures+=("less than 40 GiB free under $HOME for the machine's disks and images")
    look "$MICROPOD" update status || true
    look "$MICROPOD" runtime ls || failures+=("micropod runtime ls failed")
    look "$MICROPOD" setup --dry-run --cpus "$CPUS" --memory-mib "$MEMORY" --cache-disk-size "$CACHE_DISK" \
        --no-start || failures+=("micropod setup --dry-run reports a step that would fail")
    if [ ${#failures[@]} -gt 0 ]; then
        for failure in "${failures[@]}"; do note "!! $failure"; done
        exit 1
    fi
    note "== preflight passed"
    ;;
convert)
    zstd_path >/dev/null || { note "!! zstd is not installed (brew install zstd); run preflight"; exit 1; }
    # 1-3: runtime files, disk and cache disk from the app bundle; no boot yet.
    step "$MICROPOD" setup --cpus "$CPUS" --memory-mib "$MEMORY" --cache-disk-size "$CACHE_DISK" --no-start
    # The bundled base disk is 4 GiB: grow it before the first boot.
    step "$MICROPOD" machine disk grow --os "$OS_DISK"
    # launchd owns the machine from now on (starts it now and at login).
    step "$MICROPOD" machine autostart on
    wait_for_docker "$HVF_SOCK" 300
    # The docker context's builder is chosen from the running engine.
    step "$MICROPOD" docker install --use
    step "$MICROPOD" runtime use hvf
    # Otherwise the Apple Docker shim takes ~/.micropod/docker.sock back.
    step "$MICROPOD" runtime disable apple
    restart_app
    wait_for_docker "$SHIM_SOCK" 120
    note "== converted. Next: scripts/rig_cutover_hvf.sh verify, then re-wire Cuttlefish (docs/rig-cutover.md)"
    ;;
verify)
    look "$MICROPOD" runtime ls
    look "$MICROPOD" machine status
    look "$MICROPOD" update status
    note "\$ readlink $SHIM_SOCK"
    note "$(readlink "$SHIM_SOCK" || echo "(not a symlink)")"
    for socket in "$HVF_SOCK" "$SHIM_SOCK"; do
        start=$(date +%s)
        look "$DOCKER" -H "unix://$socket" run --rm "$IMAGE" echo ok
        note "docker run through $socket took $(($(date +%s) - start)) s"
    done
    note "== verified"
    ;;
rollback)
    step "$MICROPOD" machine autostart off --force
    step "$MICROPOD" machine stop
    step "$MICROPOD" runtime enable apple
    step "$MICROPOD" runtime use apple
    # Re-selects the docker context `micropod docker install --use` replaced.
    step "$MICROPOD" docker uninstall
    restart_app
    wait_for_docker "$SHIM_SOCK" 180
    note "== back on the Apple runtime; ~/.micropod/hvf is kept. Restore Cuttlefish's settings (docs/rig-cutover.md)"
    ;;
esac
