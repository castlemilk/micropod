#!/usr/bin/env bash
# Install, remove or inspect this repository's self-hosted GitHub Actions
# runner on a Cuttlefish rig (a Mac that runs the Cuttlefish agent). ci.yml
# sends its macOS jobs to runners labelled micropod-ci (the changes job says
# when), and build-test's parts to those also labelled micropod-ci-swift; run
# this on each rig that should take them, as the rig's user.
#
#   scripts/ci_rig_runner.sh install     [--cuttle PATH] [--swift | --no-swift] [--release-signing] [--force]
#   scripts/ci_rig_runner.sh uninstall   [--release-signing] [--force]
#   scripts/ci_rig_runner.sh status      [--release-signing]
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
#   hook         ~/.cuttlefish/runner-hooks/castlemilk_micropod/: job-started.sh
#                (scripts/ci_rig_hook.sh with this rig's paths),
#                scripts/ci_rig_guard.py, and checksums.sha256: the SHA-256
#                of those two, the runner's .env and .path, the keepalive and
#                the LaunchAgent, which the hook checks before every job;
#                stopped-jobs.log, the jobs the hook stopped and why (GitHub
#                keeps no log of a job whose Runner.Worker was killed)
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
#   ACTIONS_RUNNER_HOOK_JOB_STARTED  the hook (scripts/ci_rig_hook.sh says
#       what it does): it stops every job a fork could have written (a
#       fork's pull request, any event but push, workflow_dispatch and a
#       same-repository pull_request) by killing the job's Runner.Worker,
#       and every job while a file it checks differs from the record; it
#       readies the persistent workspace for checkout (ci_rig_guard.py),
#       then runs the rig's own pre-job hook
#       (~/.cuttlefish/bin/runner-pre-job-hook.sh: it empties the runner's
#       gcloud configuration, CLOUDSDK_CONFIG, and checks the disk; it is
#       Cuttlefish's, which updates it, so not in the record)
#   GH_CONFIG_DIR=<runner>/_gh       gh, and git's gh credential helper, find no
#                                    login: a job uses the GITHUB_TOKEN it is given
#   GIT_CONFIG_GLOBAL=<runner>/_gitconfig, GIT_CONFIG_NOSYSTEM=1
#                                    git reads neither ~/.gitconfig, which any job
#                                    can write, nor the system's (its osxkeychain
#                                    helper); the hook empties _gitconfig each job
#   DOCKER_CONFIG=<runner>/_docker-empty   no registry logins (ci.yml uses no Docker)
#   SSH_AUTH_SOCK=/dev/null          not the rig user's ssh-agent
#   RIG_SKIP_DOCKER_PREFLIGHT=1      the rig hook does not probe a container runtime
# These keep the rig user's credentials out of a job's ordinary tools. They are
# no boundary, and nor is the hook against a job it lets through: every job
# runs as the rig's user, as the runner, the hook and their records do. A
# job can read that user's files and keychain (the gh login the keepalive
# mints tokens with included), rewrite the hook and its record together,
# change .env, the toolchains and caches later jobs use, or start the runner
# without the hook. The record only detects accidental drift: a job can
# rewrite it, and what it does not cover runs at every job start too
# (~/.cuttlefish/bin/runner-pre-job-hook.sh and the cuttle it runs, the
# runner's run.sh and bin/*.dll). So the hook keeps a fork's code off the
# rig, and keeps checkout's git from running what an earlier job left in
# the workspace or git's configuration; code from this repository (a push,
# a dispatch, a pull request from a branch of it) stays fully trusted with
# the rig user's account until the runner has a user of its own.
#
# Isolation needs the owner, with sudo, and is not done here. Root-owned
# hook files alone change nothing while the runner runs as the rig's user,
# which owns the runner's .env, binaries and credentials and its
# LaunchAgents. A user of its own keeps a job, and whatever it changes (the
# hook's .env line included), away from the owner's account (keychain, gh
# and ssh logins, the other runners), though not from later jobs of that
# user (that takes a fresh machine per job). Untested here; on each rig:
#   sudo sysadminctl -addUser micropodci -fullName 'Micropod CI' -password "$(openssl rand -base64 24)"
#   sudo -iu micropodci /bin/bash -c 'mkdir runner && cd runner && curl -fsSL https://github.com/actions/runner/releases/download/v2.338.2/actions-runner-osx-arm64-2.338.2.tar.gz | tar xz'
#   gh api -X POST repos/castlemilk/micropod/actions/runners/registration-token --jq .token |
#     sudo -iu micropodci /bin/bash -c 'cd runner && ./config.sh --unattended --disableupdate --url https://github.com/castlemilk/micropod --name "micropodci-$(hostname -s)" --labels cuttlefish,micropod-ci --token "$(cat)"'
#   sudo install -d -o root -g wheel -m 755 /Library/MicropodCI
#   sudo install -o root -g wheel -m 644 scripts/ci_rig_guard.py /Library/MicropodCI/
#   sed -e 's|@REPO@|castlemilk/micropod|' -e 's|@RUNNER_DIR@|/Users/micropodci/runner|' \
#       -e 's|@HOOK_DIR@|/Library/MicropodCI|' -e 's|@RIG_HOOK@|/usr/bin/true|' scripts/ci_rig_hook.sh |
#     sudo tee /Library/MicropodCI/job-started.sh >/dev/null && sudo chmod 755 /Library/MicropodCI/job-started.sh
#   sudo shasum -a 256 /Library/MicropodCI/job-started.sh /Library/MicropodCI/ci_rig_guard.py |
#     sudo tee /Library/MicropodCI/checksums.sha256 >/dev/null
#   echo ACTIONS_RUNNER_HOOK_JOB_STARTED=/Library/MicropodCI/job-started.sh | sudo -u micropodci tee -a /Users/micropodci/runner/.env
#   P=/Library/LaunchDaemons/sh.micropodci.runner.plist
#   sudo /usr/libexec/PlistBuddy -c 'Add :Label string sh.micropodci.runner' -c 'Add :UserName string micropodci' \
#       -c 'Add :ProgramArguments array' -c 'Add :ProgramArguments:0 string /Users/micropodci/runner/run.sh' \
#       -c 'Add :EnvironmentVariables dict' -c 'Add :EnvironmentVariables:HOME string /Users/micropodci' \
#       -c 'Add :RunAtLoad bool true' -c 'Add :KeepAlive bool true' "$P"
#   sudo launchctl bootstrap system "$P"
#   scripts/ci_rig_runner.sh uninstall    # as the rig's user: this runner goes
# This install cannot do it: Cuttlefish's register mints a registration
# token with an admin gh login at every start, and that login must not live
# in micropodci's account.
#
# GitHub queues a job for a runner that is busy or offline, for up to 24
# hours. With every rig down, set the repository variable CI_RUNNER=hosted
# (gh variable set CI_RUNNER --body hosted) to send ci.yml to GitHub's
# runners, and delete it (gh variable delete CI_RUNNER) to come back.
#
# install stops the runner before it changes anything, refusing while the
# runner runs a job (unless --force), and replaces each file whole.
#
# uninstall stops the runner (refusing while it runs a job, unless --force),
# deletes its GitHub registration and removes everything above, the work
# directory and its build included.
set -euo pipefail

RELEASE_SIGNING=0

configure_profile() {
    if [ "$RELEASE_SIGNING" = 1 ]; then
        SLUG="${REPO//\//_}_release"
        LABELS="self-hosted,cuttlefish,release-signing"
        NAME="cuttlefish-$(hostname -s)-release"
    else
        SLUG="${REPO//\//_}"
        LABELS="self-hosted,cuttlefish,micropod-ci"
        NAME="cuttlefish-$(hostname -s)"
    fi
    RUNNER_DIR="${RIG_HOME}/github-runners/${SLUG}"
    HOOK_DIR="${RIG_HOME}/runner-hooks/${SLUG}"
    WRAPPER="${RIG_HOME}/runners/keepalive-${SLUG}.sh"
    LABEL="sh.cuttlefish.github-runner.${SLUG}"
    PLIST="${HOME}/Library/LaunchAgents/${LABEL}.plist"
    LOG="/tmp/cuttlefish-runner-${SLUG}.log"
    RECORD="${HOOK_DIR}/checksums.sha256"
}

REPO="castlemilk/micropod"
SWIFT_LABEL="micropod-ci-swift"
RIG_HOME="${HOME}/.cuttlefish"
RIG_HOOK="${RIG_HOME}/bin/runner-pre-job-hook.sh"
# How often install asks GitHub whether the runner is online (scripts/test_ci_rig_runner.py: less).
POLL_SECONDS="${CI_RIG_POLL_SECONDS:-10}"
# The PATH of the keepalive, so of the runner and its jobs (write_keepalive).
RUNNER_PATH="/usr/bin:/bin:/usr/sbin:/sbin:${HOME}/.cargo/bin:/usr/local/bin:/opt/homebrew/bin"
DOMAIN="gui/$(id -u)"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
configure_profile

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
    local cuttle="" gh swift="" labels="" force=0
    while [ $# -gt 0 ]; do
        case "$1" in
            --cuttle) cuttle="$2"; shift 2 ;;
            --swift) swift=yes; shift ;;
            --no-swift) swift=no; shift ;;
            --release-signing) RELEASE_SIGNING=1; shift ;;
            --force) force=1; shift ;;
            *) die "unknown install option $1" ;;
        esac
    done
    configure_profile
    labels="$LABELS"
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
    if [ "$RELEASE_SIGNING" = 0 ]; then
        if [ -z "$swift" ]; then
            if runs_a_copied_system_tool; then swift=yes; else
                swift=no
                echo "  ..  a copy of /bin/sleep is killed at launch on this Mac (macOS $(sw_vers -productVersion)), as some Swift tests' copies would be: no ${SWIFT_LABEL}"
            fi
        fi
        if [ "$swift" = yes ]; then labels="${labels},${SWIFT_LABEL}"; fi
    fi
    ok "labels ${labels}"

    # The runner stops before its hook and record change: a job that started
    # meanwhile would run a hook that is half written, or none (a missing
    # hook fails only its own step, and the job goes on).
    if [ "$(runner_field .busy 2>/dev/null || true)" = true ] && [ "$force" = 0 ]; then
        die "${NAME} is running a job; wait for it, or pass --force to fail that job"
    fi
    stop_agent
    ok "runner stopped"
    mkdir -p "$HOOK_DIR" "$RUNNER_DIR" "$(dirname "$WRAPPER")" "$(dirname "$PLIST")"
    write_hook
    ok "hook ${HOOK_DIR}/job-started.sh"

    write_plist
    if [ "$RELEASE_SIGNING" = 1 ]; then
        if ! [ -x "${RUNNER_DIR}/config.sh" ] || ! [ -x "${RUNNER_DIR}/run.sh" ] || ! [ -e "${RUNNER_DIR}/bin/Runner.Listener" ]; then
            local src="${RIG_HOME}/github-runners/${REPO//\//_}"
            if [ -x "${src}/config.sh" ] && [ -x "${src}/run.sh" ] && [ -d "${src}/bin" ] && [ -d "${src}/externals" ]; then
                cp -RL "${src}/bin" "${src}/externals" "${RUNNER_DIR}/"
                for f in config.sh env.sh run.sh run-helper.sh run-helper.sh.template safe_sleep.sh; do
                    [ -e "${src}/${f}" ] && cp -L "${src}/${f}" "${RUNNER_DIR}/${f}"
                done
                ok "copied actions/runner runtime from ${src}"
            else
                die "install the base micropod-ci runner first (${src}) before installing --release-signing"
            fi
        fi
        # Configure unattended registration with --replace under release-signing labels.
        local token
        token="$(gh api -X POST "repos/${REPO}/actions/runners/registration-token" --jq .token)"
        (
            cd "$RUNNER_DIR"
            export PATH="$RUNNER_PATH"
            ./config.sh --unattended --replace --url "https://github.com/${REPO}" \
                --name "$NAME" --labels "$labels" --work "_work" --token "$token"
        )
        ok "configured ${NAME} (${labels})"
    else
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
    fi

    # register keeps these from now on (config.sh keeps the lines it finds,
    # and register adds CLOUDSDK_CONFIG=<runner>/_gcloud).
    mkdir -p "${RUNNER_DIR}/_gh" "${RUNNER_DIR}/_docker-empty"
    chmod 700 "${RUNNER_DIR}/_gh" "${RUNNER_DIR}/_docker-empty"
    : | replace "${RUNNER_DIR}/_gitconfig" 600
    touch "${RUNNER_DIR}/.env"
    set_env ACTIONS_RUNNER_HOOK_JOB_STARTED "${HOOK_DIR}/job-started.sh"
    set_env GH_CONFIG_DIR "${RUNNER_DIR}/_gh"
    set_env GIT_CONFIG_GLOBAL "${RUNNER_DIR}/_gitconfig"
    set_env GIT_CONFIG_NOSYSTEM 1
    set_env DOCKER_CONFIG "${RUNNER_DIR}/_docker-empty"
    set_env SSH_AUTH_SOCK /dev/null
    set_env RIG_SKIP_DOCKER_PREFLIGHT 1
    if [ "$RELEASE_SIGNING" = 1 ]; then
        set_env CI_RIG_RELEASE_ONLY 1
    else
        set_env CI_RIG_RELEASE_ONLY 0
    fi
    # What register's config.sh writes there (env.sh: echo $PATH>.path).
    printf '%s\n' "$RUNNER_PATH" | replace "${RUNNER_DIR}/.path" 644
    ok "runner environment ${RUNNER_DIR}/.env and .path"
    write_keepalive "$gh" "$cuttle" "$labels"
    write_record
    start_and_wait "${labels##*,}"
    check_record || die "registering changed a file after install recorded it (above); every job will be refused until that is fixed"
    ok "record ${RECORD} matches"
}

# replace <path> <mode>: stdin becomes <path> through a temporary file
# beside it and a rename, so nothing ever reads it half written or finds
# it missing.
replace() {
    local tmp
    tmp="$(mktemp "$(dirname "$1")/.$(basename "$1").XXXXXX")" || return 1
    if cat >"$tmp" && chmod "$2" "$tmp" && mv -f "$tmp" "$1"; then return 0; fi
    rm -f "$tmp"
    return 1
}

# write_hook: the job-started hook, from scripts/ci_rig_hook.sh with this
# rig's paths, and the guard it runs, outside any checkout; each replaced
# whole, the hook only once it parses.
write_hook() {
    local value hook
    for value in "$REPO" "$RUNNER_DIR" "$HOOK_DIR" "$RIG_HOOK"; do
        case "$value" in *"'"* | *"|"* | *"&"* | *"\\"*) die "the hook cannot hold the path ${value}" ;; esac
    done
    replace "${HOOK_DIR}/ci_rig_guard.py" 644 <"${HERE}/ci_rig_guard.py" || die "could not write ${HOOK_DIR}/ci_rig_guard.py"
    hook="$(sed -e "s|@REPO@|${REPO}|g" -e "s|@RUNNER_DIR@|${RUNNER_DIR}|g" \
        -e "s|@HOOK_DIR@|${HOOK_DIR}|g" -e "s|@RIG_HOOK@|${RIG_HOOK}|g" "${HERE}/ci_rig_hook.sh")" ||
        die "could not read ${HERE}/ci_rig_hook.sh"
    ! printf '%s\n' "$hook" | grep -q '@[A-Z_]*@' || die "the hook kept a placeholder"
    printf '%s\n' "$hook" | /bin/bash -n || die "the hook does not parse"
    printf '%s\n' "$hook" | replace "${HOOK_DIR}/job-started.sh" 755 || die "could not write ${HOOK_DIR}/job-started.sh"
}

# write_record: the checksums the hook checks before every job. The rig
# hook is Cuttlefish's, which updates it, so it is not among them.
write_record() {
    shasum -a 256 "${HOOK_DIR}/job-started.sh" "${HOOK_DIR}/ci_rig_guard.py" \
        "${RUNNER_DIR}/.env" "${RUNNER_DIR}/.path" "$WRAPPER" "$PLIST" | replace "$RECORD" 644 ||
        die "could not write ${RECORD}"
    ok "record ${RECORD}"
}

# check_record: the files are as recorded (as the hook checks).
check_record() { shasum -a 256 -c -q "$RECORD"; }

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
# the labels, and the PATH its jobs get (RUNNER_PATH: register's config.sh
# writes it to the runner's .path). macOS's own bash, git and python3 come
# first: on a Mac with provenance tracking, Homebrew's tag every file they
# and their children create with com.apple.provenance (Gamma-64GB's do),
# which a hosted runner never does, and the Swift tests that check a copy's
# extended attributes or run a copied executable then fail. rustup's cargo
# for vmm-rust; Homebrew last, for anything else.
#
# The registration token goes to register as --token, the only way it takes
# one besides a GitHub App key, so it sits in the supervisor's arguments
# (ps shows them to the rig's user, and so to every job) until it expires,
# an hour after the keepalive minted it: long enough for a job to register
# a runner of its own. Cuttlefish should take it from a file or the
# environment instead.
# printf, not heredocs, as Cuttlefish's scripts/onboard-repo.sh writes its
# files: bash 5.1 and later can deadlock on a heredoc bigger than a pipe.
write_keepalive() {
    if [ "$RELEASE_SIGNING" = 1 ]; then
        printf '%s\n' \
            '#!/usr/bin/env bash' \
            'set -euo pipefail' \
            "export PATH=\"${RUNNER_PATH}\"" \
            "cd '${RUNNER_DIR}'" \
            "exec '${RUNNER_DIR}/run.sh'" \
            | replace "$WRAPPER" 755 || die "could not write $WRAPPER"
        ok "keepalive $WRAPPER (labels $3)"
        return 0
    fi
    printf '%s\n' \
        '#!/usr/bin/env bash' \
        'set -euo pipefail' \
        "export PATH=\"${RUNNER_PATH}\"" \
        "TOKEN=\"\$('$1' api -X POST 'repos/${REPO}/actions/runners/registration-token' --jq .token)\"" \
        "exec '$2' agent github-runner register --watchdog-min-offline 35m --repo '${REPO}' --name '${NAME}' --labels '$3' --token \"\$TOKEN\"" \
        | replace "$WRAPPER" 755 || die "could not write $WRAPPER"
    ok "keepalive $WRAPPER (labels $3)"
}

# write_plist: onboard-repo.sh's LaunchAgent. Umask 18 is octal 022.
# ProcessType=Interactive keeps the runner off macOS's daemon/Background QoS
# (PRI 20, restricted to E-cores on Apple Silicon, which causes .NET
# Runner.Worker 30s handshake timeouts and 10x slower Swift builds under load).
write_plist() {
    printf '%s\n' \
        '<?xml version="1.0" encoding="UTF-8"?>' \
        '<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">' \
        '<plist version="1.0">' \
        '<dict>' \
        "  <key>Label</key><string>${LABEL}</string>" \
        '  <key>ProgramArguments</key>' \
        "  <array><string>${WRAPPER}</string></array>" \
        '  <key>ProcessType</key><string>Interactive</string>' \
        '  <key>RunAtLoad</key><true/>' \
        '  <key>KeepAlive</key><true/>' \
        '  <key>ThrottleInterval</key><integer>30</integer>' \
        '  <key>Umask</key><integer>18</integer>' \
        "  <key>StandardOutPath</key><string>${LOG}</string>" \
        "  <key>StandardErrorPath</key><string>${LOG}</string>" \
        '</dict>' \
        '</plist>' \
        | replace "$PLIST" 644 || die "could not write $PLIST"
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
        /bin/sleep "$POLL_SECONDS"
        labels="$(runner_field 'select(.status == "online") | [.labels[].name] | join(",")' 2>/dev/null || true)"
        case ",${labels}," in *",$1,"*) ok "${NAME} online: ${labels}"; return 0 ;; esac
    done
    die "${NAME} is not online with $1 after 4 minutes (labels '${labels}'); see ${LOG}"
}

cmd_uninstall() {
    local force=0 busy id
    while [ $# -gt 0 ]; do
        case "$1" in
            --release-signing) RELEASE_SIGNING=1; shift ;;
            --force) force=1; shift ;;
            *) die "unknown uninstall option $1" ;;
        esac
    done
    configure_profile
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
    if [ "$RELEASE_SIGNING" = 0 ]; then
        "$(cuttle_bin)" agent github-runner deregister --repo "$REPO" >/dev/null 2>&1 || true
    fi
    rm -f "$PLIST" "$WRAPPER"
    rm -rf "$HOOK_DIR" "$RUNNER_DIR"
    ok "removed ${PLIST}, ${WRAPPER}, ${HOOK_DIR} and ${RUNNER_DIR}"
}

cmd_status() {
    while [ $# -gt 0 ]; do
        case "$1" in
            --release-signing) RELEASE_SIGNING=1; shift ;;
            *) die "unknown status option $1" ;;
        esac
    done
    configure_profile
    launchctl print "${DOMAIN}/${LABEL}" 2>/dev/null | grep -E '^\s+(state|pid|last exit code) =' || echo "  ${LABEL} is not loaded"
    if check_record >/dev/null 2>&1; then echo "  record ${RECORD} matches"; else
        echo "  record ${RECORD} does not match: the hook refuses every job"
        check_record 2>&1 | sed 's/^/    /' || true
    fi
    [ ! -f "${HOOK_DIR}/stopped-jobs.log" ] || tail -3 "${HOOK_DIR}/stopped-jobs.log" | sed 's/^/  stopped: /'
    gh api "repos/${REPO}/actions/runners?per_page=100" \
        --jq '.runners[] | "  \(.name)  \(.status)  busy=\(.busy)  \([.labels[].name] | join(","))"'
    [ -f "$LOG" ] && tail -5 "$LOG" | sed 's/^/  log: /'
}

# Sourced (scripts/test_ci_rig_runner.py), it only defines the above.
[ "${BASH_SOURCE[0]}" = "$0" ] || return 0
cmd="${1:-}"
[ $# -gt 0 ] && shift
case "$cmd" in
    install) cmd_install "$@" ;;
    uninstall) cmd_uninstall "$@" ;;
    status) cmd_status "$@" ;;
    *) sed -n '2,10p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac
