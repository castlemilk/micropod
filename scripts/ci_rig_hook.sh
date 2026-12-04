#!/bin/bash
# @REPO@'s Cuttlefish rig runner: its job-started hook
# (ACTIONS_RUNNER_HOOK_JOB_STARTED in the runner's .env). This is the
# template in scripts/ci_rig_hook.sh; scripts/ci_rig_runner.sh install
# writes it, with the values below, next to ci_rig_guard.py outside any
# checkout, and records the checksums of both and of the runner's
# configuration in checksums.sha256.
#
# The runner runs this from the job's Runner.Worker before the job's first
# step, and a failed hook does not stop the job: the runner marks it failed
# but still runs its `if: always()` steps and its actions' pre steps
# (actions/runner, JobExtension: the hook is a pre-job step whose condition
# is always()). So a job this refuses is stopped here: stop_job kills the
# job's Runner.Worker, and GitHub fails the job without running any more of
# it. The runner then uploads no log of the job, so GitHub shows it failed
# with no log and no annotation (the error shows only while it runs, in the
# live log); stopped-jobs.log, next to this, says which job and why.
#
# 1. Every file install recorded is as it was. That detects a change made
#    since, by a job or anyone else; it cannot prevent one. The hook, its
#    records and the runner belong to the rig's user, as every job does, so
#    a job can rewrite them all, records included (see ci_rig_runner.sh).
# 2. ci_rig_guard.py: only a job a fork cannot have written runs, and its
#    workspace is prepared before its checkout runs git there.
# 3. The pre-job hook every runner of this rig runs (Cuttlefish's: gcloud
#    configuration, disk).
#
# Never run it by hand: outside a job it finds no Runner.Worker and kills
# its own process group.
#
# The runner runs this as bash -e -o pipefail <file>. Not -e: whatever fails
# must end in stop_job, not in a plain exit the runner goes on from.
set +e
set -uo pipefail
PATH=/usr/bin:/bin:/usr/sbin:/sbin
export PATH
REPO='@REPO@'
RUNNER_DIR='@RUNNER_DIR@'
HOOK_DIR='@HOOK_DIR@'
RIG_HOOK='@RIG_HOOK@'
WORKER="${RUNNER_DIR}/bin/Runner.Worker"
case "$RUNNER_DIR" in
@*) echo "$0 is a template: scripts/ci_rig_runner.sh install writes the hook from it" >&2; exit 2 ;;
esac

# workers: the processes running this runner's Runner.Worker.
workers() {
    ps -A -o pid=,args= | while read -r pid args; do
        case "$args" in "$WORKER" | "$WORKER "*) echo "$pid" ;; esac
    done
}

# stop_job <reason> [logged]: fail the job and run nothing more of it, by
# killing its Runner.Worker: the nearest ancestor of this hook that runs
# <runner>/bin/Runner.Worker. Failing closed when there is none: any
# Runner.Worker of this runner (it runs one job at a time), and with none
# of those either, this hook's process group, which is the runner's own
# (run.sh, its Runner.Listener and their children; Cuttlefish's supervisor
# starts it again). The reason goes to the job's log (unless the guard has
# logged it) and to stopped-jobs.log.
stop_job() {
    local pid=$PPID args found=""
    [ "${2:-}" = logged ] || echo "::error title=Not run on a Cuttlefish rig::${RUNNER_NAME:-this rig runner} refused this job: $1"
    printf '%s %s run %s attempt %s job %s (%s): %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "${GITHUB_REPOSITORY:-?}" \
        "${GITHUB_RUN_ID:-?}" "${GITHUB_RUN_ATTEMPT:-?}" "${GITHUB_JOB:-?}" "${GITHUB_EVENT_NAME:-?}" "$1" \
        >>"${HOOK_DIR}/stopped-jobs.log" 2>/dev/null
    # Nothing of the job runs while its hook does: this gives the worker
    # time to send GitHub the job's log so far, the error above included.
    sleep 2
    while [ "${pid:-0}" -gt 1 ]; do
        args="$(ps -o args= -p "$pid" 2>/dev/null)"
        case "$args" in
        "$WORKER" | "$WORKER "*)
            echo "stopping the job: killing its Runner.Worker ($pid)"
            kill -KILL "$pid"
            exit 1
            ;;
        esac
        pid="$(ps -o ppid= -p "$pid" 2>/dev/null | tr -d ' ')"
    done
    for pid in $(workers); do
        found=1
        echo "stopping the job: this hook has no Runner.Worker above it; killing ${WORKER} ($pid)"
        kill -KILL "$pid"
    done
    [ -z "$found" ] || exit 1
    echo "stopping the job: no Runner.Worker of ${RUNNER_DIR} runs; killing this runner's process group"
    kill -KILL 0
    exit 1
}

cd / || stop_job "the hook could not leave the job's directory"
if ! failed="$(shasum -a 256 -c -q "${HOOK_DIR}/checksums.sha256" 2>&1)"; then
    stop_job "the runner's files differ from what scripts/ci_rig_runner.sh install recorded ($(echo "$failed" | tr '\n' ' ')). Find out what changed them, then install again."
fi
guard="$(python3 -I "${HOOK_DIR}/ci_rig_guard.py" --repository "$REPO" --runner-dir "$RUNNER_DIR" 2>&1)"
status=$?
printf '%s\n' "$guard"
case "$status" in
0) ;;
1) stop_job "$(printf '%s\n' "$guard" | sed -n 's/^::error title=[^:]*::.* refused this job: //p' | head -n 1)" logged ;;
*) stop_job "ci_rig_guard.py failed (exit status ${status})" ;;
esac
exec "$RIG_HOOK"
