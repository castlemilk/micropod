#!/usr/bin/env bash
# Install, remove or inspect this repository's self-hosted GitHub Actions
# runner on a Cuttlefish rig (a Mac that runs the Cuttlefish agent). ci.yml
# sends its macOS jobs to runners labelled micropod-ci (the changes job says
# when), and build-test's parts to those also labelled micropod-ci-swift; run
# this on each rig that should take them, as the rig's user.
#
#   scripts/ci_rig_runner.sh install     [--cuttle PATH] [--swift | --no-swift]
#   scripts/ci_rig_runner.sh uninstall   [--force]
#   scripts/ci_rig_runner.sh status
#
# The runner is a Cuttlefish one, laid out as Cuttlefish's
# scripts/onboard-repo.sh --persist lays it out, so the agent's runner
# inventory, `cuttle agent doctor` and the rig's maintenance recognise it.
# (onboard-repo.sh itself refuses a rig whose `cuttle agent doctor` fails for
# reasons of its own, and registers no labels, name or job environment.) One
# runner per rig and repository: it takes one job at a time, so two jobs
# never share its work directory.
#
#   LaunchAgent  ~/Library/LaunchAgents/sh.cuttlefish.github-runner.castlemilk_micropod.plist
#                (KeepAlive; log /tmp/cuttlefish-runner-castlemilk_micropod.log)
#   keepalive    ~/.cuttlefish/runners/keepalive-castlemilk_micropod.sh: mints a
#                registration token with gh on every start and execs
#                `cuttle agent github-runner register` (name cuttlefish-<host>,
#                labels self-hosted,cuttlefish,micropod-ci[,micropod-ci-swift]
#                plus the runner's own macOS and ARM64, and
#                --watchdog-min-offline 35m as the rig's other
#                keepalives), which downloads actions/runner and supervises it
#   runner       ~/.cuttlefish/github-runners/castlemilk_micropod/ (its _work
#                keeps the checkout and its .build between jobs)
#   hook         ~/.cuttlefish/runner-hooks/castlemilk_micropod/: the job-started
#                hook and scripts/ci_rig_guard.py, copied out of the checkout so
#                no job can change them
#
# micropod-ci-swift: install adds it when a copy of /bin/sleep runs on this
# Mac. Some Swift tests run copies of /bin/sleep, /bin/cat or /usr/bin/nc,
# and macOS 26.5.2 (Gamma-64GB) kills such a copy at launch where 26.5.1
# runs it; --swift or --no-swift decides instead (a rig too loaded for the
# tests' timing, say).
#
# The runner's .env (read when it starts) gives every job the lines below.
# A first install registers once under the label micropod-ci-setup, which no
# workflow asks for, then writes .env and registers again with micropod-ci:
# register replaces a directory without a complete runner, .env included, so
# the runner never takes a micropod-ci job without them.
#   ACTIONS_RUNNER_HOOK_JOB_STARTED  the hook: ci_rig_guard.py fails any job a
#       fork could have written (a fork's pull request, any event but push,
#       workflow_dispatch and a same-repository pull_request), empties the
#       runner's gh configuration, then runs the rig's own pre-job hook
#       (~/.cuttlefish/bin/runner-pre-job-hook.sh: it empties the runner's
#       gcloud configuration, CLOUDSDK_CONFIG, and checks the disk)
#   GH_CONFIG_DIR=<runner>/_gh       gh, and git's gh credential helper, find no
#                                    login: a job uses the GITHUB_TOKEN it is given
#   DOCKER_CONFIG=<runner>/_docker-empty   no registry logins (ci.yml uses no Docker)
#   SSH_AUTH_SOCK=/dev/null          not the rig user's ssh-agent
#   RIG_SKIP_DOCKER_PREFLIGHT=1      the rig hook does not probe a container runtime
# These keep the rig user's credentials out of a job's ordinary tools. They are
# no boundary: a job runs as the rig's user and can read that user's files.
# Only trusted code may run here; that is what the hook enforces.
#
# GitHub queues a job for a runner that is busy or offline, for up to 24
# hours. With every rig down, set the repository variable CI_RUNNER=hosted
# (gh variable set CI_RUNNER --body hosted) to send ci.yml to GitHub's
# runners, and delete it (gh variable delete CI_RUNNER) to come back.
#
# uninstall stops the runner (refusing while it runs a job, unless --force),
# deletes its GitHub registration and removes everything above, the work
# directory and its build included.
set -euo pipefail

REPO="castlemilk/micropod"
SLUG="${REPO//\//_}"
LABELS="self-hosted,cuttlefish,micropod-ci"
SWIFT_LABEL="micropod-ci-swift"
RIG_HOME="${HOME}/.cuttlefish"
RUNNER_DIR="${RIG_HOME}/github-runners/${SLUG}"
HOOK_DIR="${RIG_HOME}/runner-hooks/${SLUG}"
WRAPPER="${RIG_HOME}/runners/keepalive-${SLUG}.sh"
LABEL="sh.cuttlefish.github-runner.${SLUG}"
PLIST="${HOME}/Library/LaunchAgents/${LABEL}.plist"
LOG="/tmp/cuttlefish-runner-${SLUG}.log"
RIG_HOOK="${RIG_HOME}/bin/runner-pre-job-hook.sh"
NAME="cuttlefish-$(hostname -s)"
DOMAIN="gui/$(id -u)"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

die() { echo "ci_rig_runner: $*" >&2; exit 1; }
ok() { echo "  ok  $*"; }

gh_bin() {
    # The LaunchAgent runs in the rig user's login session, where Homebrew's
    # gh reads its login from the keychain.
    if [ -x /opt/homebrew/bin/gh ]; then echo /opt/homebrew/bin/gh; else command -v gh || die "gh is not installed"; fi
}

cuttle_bin() {
    # The rig's pinned runner supervisor when it has one (as the rig's other
    # keepalives run), else the cuttle on PATH.
    local pinned="" candidate
    for candidate in "${RIG_HOME}"/bin/cuttle-gha-runner-*; do
        [ -x "$candidate" ] || continue
        [ -z "$pinned" ] || [ "$candidate" -nt "$pinned" ] && pinned="$candidate"
    done
    if [ -n "$pinned" ]; then echo "$pinned"; else command -v cuttle || die "cuttle is not installed"; fi
}

runner_field() { # runner_field <jq filter>: of this rig's registration, if GitHub has one
    gh api "repos/${REPO}/actions/runners?per_page=100" --jq ".runners[] | select(.name == \"${NAME}\") | $1"
}

# set_env KEY VALUE: one KEY= line in the runner's .env, replacing any other.
set_env() {
    local env="${RUNNER_DIR}/.env" tmp
    tmp="$(mktemp "${RUNNER_DIR}/.env.XXXXXX")"
    { grep -v "^$1=" "$env" 2>/dev/null || true; printf '%s=%s\n' "$1" "$2"; } >"$tmp"
    chmod 644 "$tmp"
    mv "$tmp" "$env"
}

cmd_install() {
    local cuttle="" gh swift="" labels="$LABELS"
    while [ $# -gt 0 ]; do
        case "$1" in
            --cuttle) cuttle="$2"; shift 2 ;;
            --swift) swift=yes; shift ;;
            --no-swift) swift=no; shift ;;
            *) die "unknown install option $1" ;;
        esac
    done
    [ "$(uname -s)" = Darwin ] || die "a rig is a Mac"
    gh="$(gh_bin)"
    [ "$(gh api "repos/${REPO}" --jq .permissions.admin)" = true ] || die "gh's account is not an admin of ${REPO}"
    ok "gh is an admin of ${REPO}"
    [ -n "$cuttle" ] || cuttle="$(cuttle_bin)"
    "$cuttle" agent github-runner register --help 2>/dev/null | grep -q -- --watchdog-min-offline ||
        die "$cuttle has no 'agent github-runner register --watchdog-min-offline'"
    ok "supervisor $cuttle"
    [ -x "$RIG_HOOK" ] || die "the rig's pre-job hook $RIG_HOOK is missing (install the Cuttlefish rig first)"
    /usr/bin/python3 -I -c 'import json' || die "/usr/bin/python3 does not run (the hook needs it)"
    xcodebuild -version >/dev/null || die "xcodebuild does not run: ci.yml's macOS jobs need Xcode"
    ok "$(xcodebuild -version | tr '\n' ' ')"
    if [ -z "$swift" ]; then
        if runs_a_copied_system_tool; then swift=yes; else
            swift=no
            echo "  ..  a copy of /bin/sleep is killed at launch on this Mac (macOS $(sw_vers -productVersion)), as some Swift tests' copies would be: no ${SWIFT_LABEL}"
        fi
    fi
    if [ "$swift" = yes ]; then labels="${labels},${SWIFT_LABEL}"; fi
    ok "labels ${labels}"

    mkdir -p "$HOOK_DIR" "$RUNNER_DIR" "$(dirname "$WRAPPER")" "$(dirname "$PLIST")"
    cp "${HERE}/ci_rig_guard.py" "${HOOK_DIR}/ci_rig_guard.py"
    chmod 644 "${HOOK_DIR}/ci_rig_guard.py"
    # printf, not heredocs, as Cuttlefish's scripts/onboard-repo.sh writes its
    # files: bash 5.1 and later can deadlock on a heredoc bigger than a pipe.
    printf '%s\n' \
        '#!/bin/bash' \
        "# ${REPO}'s rig runner: its job-started hook (ACTIONS_RUNNER_HOOK_JOB_STARTED)," \
        "# written by scripts/ci_rig_runner.sh of ${REPO}. It runs before each job's first" \
        '# step; a non-zero exit fails the job at "Set up runner".' \
        'set -euo pipefail' \
        '# 1. Only jobs a fork cannot have written.' \
        "/usr/bin/python3 -I '${HOOK_DIR}/ci_rig_guard.py' --repository '${REPO}'" \
        "# 2. gh's configuration (GH_CONFIG_DIR) starts empty: no login an earlier job made." \
        "rm -rf '${RUNNER_DIR}/_gh'" \
        "mkdir -m 700 '${RUNNER_DIR}/_gh'" \
        '# 3. The pre-job hook every runner of this rig runs (gcloud configuration, disk).' \
        "exec '${RIG_HOOK}'" \
        >"${HOOK_DIR}/job-started.sh"
    chmod 755 "${HOOK_DIR}/job-started.sh"
    ok "hook ${HOOK_DIR}/job-started.sh"

    write_plist
    # Cuttlefish's register replaces a runner directory that holds no
    # complete runner, .env included, so a new runner registers once first,
    # under a label no workflow asks for, and gets its environment and its
    # micropod-ci label after: it never takes a job without its hook.
    if ! [ -x "${RUNNER_DIR}/config.sh" ] || ! [ -x "${RUNNER_DIR}/run.sh" ] || ! [ -e "${RUNNER_DIR}/bin/Runner.Listener" ]; then
        write_keepalive "$gh" "$cuttle" "self-hosted,cuttlefish,micropod-ci-setup"
        start_and_wait micropod-ci-setup
        stop_agent
        ok "runner downloaded and registered; stopped to set its environment"
    fi

    # register keeps these from now on (config.sh keeps the lines it finds,
    # and register adds CLOUDSDK_CONFIG=<runner>/_gcloud).
    mkdir -p "${RUNNER_DIR}/_gh" "${RUNNER_DIR}/_docker-empty"
    chmod 700 "${RUNNER_DIR}/_gh" "${RUNNER_DIR}/_docker-empty"
    touch "${RUNNER_DIR}/.env"
    set_env ACTIONS_RUNNER_HOOK_JOB_STARTED "${HOOK_DIR}/job-started.sh"
    set_env GH_CONFIG_DIR "${RUNNER_DIR}/_gh"
    set_env DOCKER_CONFIG "${RUNNER_DIR}/_docker-empty"
    set_env SSH_AUTH_SOCK /dev/null
    set_env RIG_SKIP_DOCKER_PREFLIGHT 1
    ok "runner environment ${RUNNER_DIR}/.env"
    write_keepalive "$gh" "$cuttle" "$labels"
    start_and_wait "${labels##*,}"
}

# runs_a_copied_system_tool: a copy of /bin/sleep runs here.
runs_a_copied_system_tool() {
    local dir status=0
    dir="$(mktemp -d)"
    cp /bin/sleep "${dir}/sleep"
    "${dir}/sleep" 0 2>/dev/null || status=$?
    rm -rf "$dir"
    return "$status"
}

# write_keepalive <gh> <cuttle> <labels>: onboard-repo.sh's keepalive, with
# what the rig's other keepalives add (a fixed name, the watchdog window),
# the labels, and the PATH its jobs get (register's config.sh writes it to
# the runner's .path). macOS's own bash, git and python3 come first: on a Mac
# with provenance tracking, Homebrew's tag every file they and their children
# create with com.apple.provenance (Gamma-64GB's do), which a hosted runner
# never does, and the Swift tests that check a copy's extended attributes or
# run a copied executable then fail. rustup's cargo for vmm-rust; Homebrew
# last, for anything else.
write_keepalive() {
    printf '%s\n' \
        '#!/usr/bin/env bash' \
        'set -euo pipefail' \
        "export PATH=\"/usr/bin:/bin:/usr/sbin:/sbin:${HOME}/.cargo/bin:/usr/local/bin:/opt/homebrew/bin\"" \
        "TOKEN=\"\$('$1' api -X POST 'repos/${REPO}/actions/runners/registration-token' --jq .token)\"" \
        "exec '$2' agent github-runner register --watchdog-min-offline 35m --repo '${REPO}' --name \"cuttlefish-\$(hostname -s)\" --labels '$3' --token \"\$TOKEN\"" \
        >"$WRAPPER"
    chmod 755 "$WRAPPER"
    ok "keepalive $WRAPPER (labels $3)"
}

# write_plist: onboard-repo.sh's LaunchAgent. Umask 18 is octal 022.
write_plist() {
    printf '%s\n' \
        '<?xml version="1.0" encoding="UTF-8"?>' \
        '<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">' \
        '<plist version="1.0">' \
        '<dict>' \
        "  <key>Label</key><string>${LABEL}</string>" \
        '  <key>ProgramArguments</key>' \
        "  <array><string>${WRAPPER}</string></array>" \
        '  <key>RunAtLoad</key><true/>' \
        '  <key>KeepAlive</key><true/>' \
        '  <key>ThrottleInterval</key><integer>30</integer>' \
        '  <key>Umask</key><integer>18</integer>' \
        "  <key>StandardOutPath</key><string>${LOG}</string>" \
        "  <key>StandardErrorPath</key><string>${LOG}</string>" \
        '</dict>' \
        '</plist>' \
        >"$PLIST"
    plutil -lint "$PLIST" >/dev/null
}

# stop_agent: unload the LaunchAgent and wait until launchd has let it go
# (the supervisor stops the listener first; bootstrap fails until then).
stop_agent() {
    launchctl bootout "${DOMAIN}/${LABEL}" 2>/dev/null || return 0
    for _ in $(seq 1 60); do
        launchctl print "${DOMAIN}/${LABEL}" >/dev/null 2>&1 || return 0
        /bin/sleep 1
    done
    die "${LABEL} did not stop within a minute"
}

# start_and_wait <label>: (re)load the LaunchAgent and wait until GitHub
# lists this rig's runner online with <label>.
start_and_wait() {
    local labels=""
    stop_agent
    launchctl bootstrap "$DOMAIN" "$PLIST"
    echo "  ..  ${LABEL} loaded; waiting for GitHub to list ${NAME} online with $1"
    for _ in $(seq 1 24); do
        /bin/sleep 10
        labels="$(runner_field 'select(.status == "online") | [.labels[].name] | join(",")' 2>/dev/null || true)"
        case ",${labels}," in *",$1,"*) ok "${NAME} online: ${labels}"; return 0 ;; esac
    done
    die "${NAME} is not online with $1 after 4 minutes (labels '${labels}'); see ${LOG}"
}

cmd_uninstall() {
    local force=0 busy id
    [ "${1:-}" = --force ] && force=1
    busy="$(runner_field .busy 2>/dev/null || true)"
    if [ "$busy" = true ] && [ "$force" = 0 ]; then
        die "${NAME} is running a job; wait for it, or pass --force to fail that job"
    fi
    stop_agent
    ok "LaunchAgent ${LABEL} stopped"
    id="$(runner_field .id 2>/dev/null || true)"
    if [ -n "$id" ]; then
        gh api -X DELETE "repos/${REPO}/actions/runners/${id}" && ok "GitHub registration ${NAME} (${id}) deleted"
    fi
    # The supervisor's record in ~/.cuttlefish/github-runners/state.json.
    "$(cuttle_bin)" agent github-runner deregister --repo "$REPO" >/dev/null 2>&1 || true
    rm -f "$PLIST" "$WRAPPER"
    rm -rf "$HOOK_DIR" "$RUNNER_DIR"
    ok "removed ${PLIST}, ${WRAPPER}, ${HOOK_DIR} and ${RUNNER_DIR}"
}

cmd_status() {
    launchctl print "${DOMAIN}/${LABEL}" 2>/dev/null | grep -E '^\s+(state|pid|last exit code) =' || echo "  ${LABEL} is not loaded"
    gh api "repos/${REPO}/actions/runners?per_page=100" \
        --jq '.runners[] | "  \(.name)  \(.status)  busy=\(.busy)  \([.labels[].name] | join(","))"'
    [ -f "$LOG" ] && tail -5 "$LOG" | sed 's/^/  log: /'
}

cmd="${1:-}"
[ $# -gt 0 ] && shift
case "$cmd" in
    install) cmd_install "$@" ;;
    uninstall) cmd_uninstall "$@" ;;
    status) cmd_status ;;
    *) sed -n '2,10p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac
