# shellcheck shell=bash
# Helpers shared by the release scripts (source it; it runs nothing).
#
# The GitHub API fails transiently (HTTP 502 "failed to get jobs" ended two
# `gh run watch --exit-status` calls during v0.14.5 while the runs went on to
# succeed). Reads here retry; a wait polls the run's status instead of
# streaming it, survives API errors for its whole bounded wait, and names
# the run URL and failing jobs when it ends badly. Dispatches are never
# retried blindly: the callers look for the run a dispatch may have started.
#
# Tunables: RELEASE_POLL_INTERVAL (20s) between status polls,
# RELEASE_WAIT_TIMEOUT (7200s) total wait for one run, RELEASE_API_ATTEMPTS (6)
# tries of one read, RELEASE_RETRY_DELAY (2s, doubling to 30s) between them.
# scripts/release_lib.test.mjs exercises these functions against a fake gh.

: "${RELEASE_POLL_INTERVAL:=20}"
: "${RELEASE_WAIT_TIMEOUT:=7200}"
: "${RELEASE_API_ATTEMPTS:=6}"
: "${RELEASE_RETRY_DELAY:=2}"

# gh_retry <gh arguments...>: a read-only gh call, retried with backoff when
# it fails transiently. Not found, unauthorized and invalid requests fail
# at once. Prints the successful attempt's stdout byte for byte (asset
# downloads too); a failed attempt prints nothing.
gh_retry() {
    local attempt=1 delay="$RELEASE_RETRY_DELAY" outfile errfile status
    outfile="$(mktemp "${TMPDIR:-/tmp}/micropod-gh.XXXXXX")"
    errfile="$(mktemp "${TMPDIR:-/tmp}/micropod-gh.XXXXXX")"
    while :; do
        status=0
        gh "$@" >"$outfile" 2>"$errfile" || status=$?
        if [ "$status" -eq 0 ]; then
            cat "$outfile"
            rm -f "$outfile" "$errfile"
            return 0
        fi
        if grep -qE 'HTTP (401|404|422)|Not Found|Bad credentials' "$errfile" || [ "$attempt" -ge "$RELEASE_API_ATTEMPTS" ]; then
            cat "$errfile" >&2
            rm -f "$outfile" "$errfile"
            return "$status"
        fi
        echo "    (gh ${1:-} ${2:-} failed, retrying in ${delay}s: $(tail -n 1 "$errfile"))" >&2
        sleep "$delay"
        attempt=$((attempt + 1))
        delay=$((delay * 2 > 30 ? 30 : delay * 2))
    done
}

# release_run_url <repo> <run-id>
release_run_url() { printf 'https://github.com/%s/actions/runs/%s\n' "$1" "$2"; }

# release_wait_run <repo> <run-id>: waits for the run to complete.
# Returns 0 when it succeeded, 1 when it concluded otherwise (naming its
# failing jobs), 2 when RELEASE_WAIT_TIMEOUT passed first (the run goes on;
# rerunning the calling script resumes). API errors only cost poll rounds.
release_wait_run() {
    local repo="$1" run="$2" url start now view status="" conclusion="" last="" errors=0 errfile
    url="$(release_run_url "$repo" "$run")"
    start="$(date +%s)"
    errfile="$(mktemp "${TMPDIR:-/tmp}/micropod-gh.XXXXXX")"
    echo "==> Waiting for $url"
    while :; do
        if view="$(gh run view "$run" -R "$repo" --json status,conclusion 2>"$errfile")" &&
            status="$(jq -er .status <<<"$view" 2>/dev/null)"; then
            errors=0
            if [ "$status" = completed ]; then
                conclusion="$(jq -r '.conclusion // ""' <<<"$view")"
                break
            fi
            if [ "$status" != "$last" ]; then
                now="$(date +%s)"
                echo "    run $run: $status ($(((now - start) / 60))m)"
                [ "$status" != waiting ] || echo "    (waiting for a deployment approval: $url)"
                last="$status"
            fi
        else
            errors=$((errors + 1))
            echo "    (GitHub API error $errors while polling run $run, will retry: $(tail -n 1 "$errfile" 2>/dev/null))" >&2
        fi
        now="$(date +%s)"
        if [ $((now - start)) -ge "$RELEASE_WAIT_TIMEOUT" ]; then
            rm -f "$errfile"
            echo "!! gave up waiting after $((now - start))s (last status: ${status:-unknown}); the run continues: $url" >&2
            echo "!! rerun the same command to resume: it finds this run instead of dispatching another" >&2
            return 2
        fi
        sleep "$RELEASE_POLL_INTERVAL"
    done
    rm -f "$errfile"
    if [ "$conclusion" = success ]; then
        echo "==> Run $run succeeded"
        return 0
    fi
    echo "!! run $run concluded '${conclusion:-unknown}': $url" >&2
    gh_retry run view "$run" -R "$repo" --json jobs --jq '.jobs[]
        | select(.conclusion != null and .conclusion != "" and .conclusion != "success" and .conclusion != "skipped" and .conclusion != "neutral")
        | "!!   job \(.name): \(.conclusion) \(.url)"' >&2 || true
    return 1
}

# release_find_new_run <repo> <workflow> <sha> <event> <after-id>: the newest
# run of <workflow> for <sha> and <event> with an ID above <after-id>, polled
# for about a minute after a dispatch or tag push. Prints its ID, or nothing.
release_find_new_run() {
    local repo="$1" workflow="$2" sha="$3" event="$4" after="$5" id=""
    for _ in $(seq 1 30); do
        id="$(gh_retry run list -R "$repo" --workflow "$workflow" --commit "$sha" --event "$event" --limit 10 \
            --json databaseId --jq "[.[] | select(.databaseId > $after) | .databaseId] | max // empty" 2>/dev/null || true)"
        [ -z "$id" ] || break
        sleep "$RELEASE_RETRY_DELAY"
    done
    printf '%s\n' "$id"
}

# release_latest_run_id <repo> <workflow>: the newest run's ID (0 if none),
# taken before a dispatch so the new run can be told apart.
release_latest_run_id() {
    gh_retry run list -R "$1" --workflow "$2" --limit 1 --json databaseId --jq '.[0].databaseId // 0'
}

# release_ci_passed <repo> <sha>: whether ci.yml passed on a push of <sha>,
# waiting for a run of it that is still going.
release_ci_passed() {
    local repo="$1" sha="$2" active
    active="$(gh_retry run list -R "$repo" --workflow ci.yml --commit "$sha" --event push --limit 20 \
        --json databaseId,status --jq '[.[] | select(.status != "completed") | .databaseId] | max // empty')"
    if [ -n "$active" ]; then
        echo "==> ci.yml is still running on $sha"
        release_wait_run "$repo" "$active" || true
    fi
    gh_retry run list -R "$repo" --workflow ci.yml --commit "$sha" --event push --limit 20 \
        --json headSha,status,conclusion |
        jq -e --arg sha "$sha" 'any(.[]; .headSha == $sha and .status == "completed" and .conclusion == "success")' >/dev/null
}

# release_drafted_at <release.json>: when the qualification run created the
# draft. GitHub's release created_at is the date of the target commit, not of
# the draft (v0.14.5: 00:26, its run started 00:54), so use the upload time
# of qualification-source.txt, which only that run uploads.
release_drafted_at() {
    jq -r '[.assets[] | select(.name == "qualification-source.txt") | .created_at][0] // empty' "$1"
}

# release_pick_qualification_run <runs.json> <source> <drafted-at>: the one
# successful release.yml workflow_dispatch run of <source> that was running
# when the draft was created; prints nothing unless exactly one matches.
# <runs.json> is a page of GET /actions/workflows/release.yml/runs.
release_pick_qualification_run() {
    jq -r --arg source "$2" --arg drafted "$3" '[.workflow_runs[]
        | select(.head_sha == $source and .event == "workflow_dispatch"
            and .status == "completed" and .conclusion == "success"
            and (.run_started_at // .created_at) <= $drafted and .updated_at >= $drafted)]
        | if length == 1 then .[0].id else empty end' "$1"
}

# release_state_file <tag> <name>: where one release step leaves its result
# for the next (task release:all), outside the work tree.
release_state_file() {
    local dir
    dir="$(git rev-parse --path-format=absolute --git-common-dir)/micropod-release"
    mkdir -p "$dir"
    printf '%s/%s.%s\n' "$dir" "$1" "$2"
}
