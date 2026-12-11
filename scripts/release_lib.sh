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
# A wait polls gently: hours-long waits (a publication waiting for its
# environment's approval) shared the API's 5,000 requests an hour with every
# other script and spent them. A rate-limited answer is waited out until the
# limit resets, never counted as an error.
#
# Tunables: RELEASE_POLL_INTERVAL (60s) between status polls,
# RELEASE_APPROVAL_POLL_INTERVAL (300s) while a run waits for a deployment
# approval, RELEASE_WAIT_TIMEOUT (7200s) total wait for one run,
# RELEASE_NOT_FOUND_GRACE (120s) before a run GitHub does not know ends the
# wait, RELEASE_API_ATTEMPTS (6) tries of one read, RELEASE_RETRY_DELAY (2s,
# doubling to 30s) between them, RELEASE_PURPOSE_WAIT (120s) for a new run to
# show what it is for, asked every RELEASE_PURPOSE_POLL (5s),
# RELEASE_RATE_LIMIT_MIN_WAIT (60s) after a secondary rate limit, which names
# no reset time, and RELEASE_RATE_LIMIT_MAX_WAIT (3600s, the primary limit's
# window) at most for one reset.
# scripts/release_lib.test.mjs exercises these functions against a fake gh.

: "${RELEASE_POLL_INTERVAL:=60}"
: "${RELEASE_APPROVAL_POLL_INTERVAL:=300}"
: "${RELEASE_WAIT_TIMEOUT:=7200}"
: "${RELEASE_NOT_FOUND_GRACE:=120}"
: "${RELEASE_API_ATTEMPTS:=6}"
: "${RELEASE_RETRY_DELAY:=2}"
: "${RELEASE_PURPOSE_WAIT:=120}"
: "${RELEASE_PURPOSE_POLL:=5}"
: "${RELEASE_RATE_LIMIT_MIN_WAIT:=60}"
: "${RELEASE_RATE_LIMIT_MAX_WAIT:=3600}"

# release_rate_limited <gh-stderr-file>: whether gh failed on one of
# GitHub's rate limits (primary: "API rate limit exceeded", HTTP 403 or 429;
# secondary: "secondary rate limit").
release_rate_limited() {
    grep -qiE 'rate limit exceeded|secondary rate limit|HTTP 429' "$1" 2>/dev/null
}

# release_rate_limit_wait: the seconds until GitHub's REST API answers again.
# A spent primary limit resets at .resources.core.reset (gh api rate_limit,
# which no limit counts); a secondary limit names no time, so
# RELEASE_RATE_LIMIT_MIN_WAIT. At most RELEASE_RATE_LIMIT_MAX_WAIT.
release_rate_limit_wait() {
    local core now wait="$RELEASE_RATE_LIMIT_MIN_WAIT"
    now="$(date +%s)"
    core="$(gh api rate_limit --jq '.resources.core | "\(.remaining) \(.reset)"' 2>/dev/null || true)"
    if [[ "$core" =~ ^0\ ([0-9]+)$ ]]; then
        wait=$((BASH_REMATCH[1] - now + 1))
        [ "$wait" -ge 0 ] || wait=0
    fi
    [ "$wait" -le "$RELEASE_RATE_LIMIT_MAX_WAIT" ] || wait="$RELEASE_RATE_LIMIT_MAX_WAIT"
    printf '%s\n' "$wait"
}

# gh_retry <gh arguments...>: a read-only gh call, retried with backoff when
# it fails transiently. Not found, unauthorized and invalid requests fail
# at once. A rate limit is waited out (release_rate_limit_wait) without
# spending an attempt, for RELEASE_RATE_LIMIT_MAX_WAIT in all. Prints the
# successful attempt's stdout byte for byte (asset downloads too); a failed
# attempt prints nothing.
gh_retry() {
    local attempt=1 delay="$RELEASE_RETRY_DELAY" outfile errfile status limited=0 pause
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
        if release_rate_limited "$errfile" && [ "$limited" -lt "$RELEASE_RATE_LIMIT_MAX_WAIT" ]; then
            pause="$(release_rate_limit_wait)"
            [ "$pause" -le $((RELEASE_RATE_LIMIT_MAX_WAIT - limited)) ] || pause=$((RELEASE_RATE_LIMIT_MAX_WAIT - limited))
            echo "    (gh ${1:-} ${2:-} hit GitHub's rate limit; waiting ${pause}s for it to reset)" >&2
            sleep "$pause"
            # A limit that has already reset still counts a second, so this ends.
            limited=$((limited + (pause > 0 ? pause : 1)))
            continue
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

# release_wait_run <repo> <run-id>: waits for the run to complete, polling
# every RELEASE_POLL_INTERVAL, or RELEASE_APPROVAL_POLL_INTERVAL while the
# run waits for a deployment approval. Returns 0 when it succeeded, 1 when it
# concluded otherwise (naming its failing jobs) or GitHub kept answering that
# no such run exists for RELEASE_NOT_FOUND_GRACE, 2 when RELEASE_WAIT_TIMEOUT
# passed first (the run goes on; rerunning the calling script resumes). A
# rate-limited poll waits for the limit to reset; other API errors only cost
# poll rounds.
release_wait_run() {
    local repo="$1" run="$2" url start now view status="" conclusion="" last="" errors=0 errfile missing="" pause
    url="$(release_run_url "$repo" "$run")"
    start="$(date +%s)"
    errfile="$(mktemp "${TMPDIR:-/tmp}/micropod-gh.XXXXXX")"
    echo "==> Waiting for $url"
    while :; do
        pause="$RELEASE_POLL_INTERVAL"
        if view="$(gh run view "$run" -R "$repo" --json status,conclusion 2>"$errfile")" &&
            status="$(jq -er .status <<<"$view" 2>/dev/null)"; then
            errors=0
            missing=""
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
            # An approval can take hours: ask less often meanwhile.
            [ "$status" != waiting ] || pause="$RELEASE_APPROVAL_POLL_INTERVAL"
        elif release_rate_limited "$errfile"; then
            # No error: the run goes on, and GitHub asks for a pause.
            pause="$(release_rate_limit_wait)"
            echo "    (GitHub's rate limit stops polling run $run; waiting ${pause}s for it to reset)" >&2
        else
            errors=$((errors + 1))
            now="$(date +%s)"
            if grep -qE 'HTTP 404|Not Found|could not find any workflow run' "$errfile" 2>/dev/null; then
                missing="${missing:-$now}"
                if [ $((now - missing)) -ge "$RELEASE_NOT_FOUND_GRACE" ]; then
                    echo "!! GitHub has no run $run in $repo ($(tail -n 1 "$errfile")); it was answered not found for $((now - missing))s: $url" >&2
                    rm -f "$errfile"
                    return 1
                fi
            else
                missing=""
            fi
            echo "    (GitHub API error $errors while polling run $run, will retry: $(tail -n 1 "$errfile" 2>/dev/null))" >&2
        fi
        now="$(date +%s)"
        if [ $((now - start)) -ge "$RELEASE_WAIT_TIMEOUT" ]; then
            rm -f "$errfile"
            echo "!! gave up waiting after $((now - start))s (last status: ${status:-unknown}); the run continues: $url" >&2
            echo "!! rerun the same command to resume: it finds this run instead of dispatching another" >&2
            return 2
        fi
        [ "$pause" -le $((RELEASE_WAIT_TIMEOUT - (now - start))) ] || pause=$((RELEASE_WAIT_TIMEOUT - (now - start)))
        sleep "$pause"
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
# waiting for a run of it that is still going. Enough for a record-only
# commit, whose run checks the records and skips the suites on evidence.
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

# release_ci_full_run <repo> <sha>: the ID of a successful ci.yml run of
# <sha>, a push or a full dispatch, in which every job ran (none skipped on
# evidence, except release-record, which only checks release records).
# Prints nothing if there is none. A skip means the job passed on an
# ancestor with the same inputs, which is enough for a commit but not for a
# release source: the whole suite must have run on the commit that ships.
release_ci_full_run() {
    local repo="$1" sha="$2" id
    for id in $(gh_retry api "repos/$repo/actions/workflows/ci.yml/runs?head_sha=$sha&status=success&per_page=50" \
        --jq '.workflow_runs[] | select((.event == "push" or .event == "workflow_dispatch") and .conclusion == "success") | .id'); do
        if gh_retry api "repos/$repo/actions/runs/$id/jobs?per_page=100" |
            jq -e '.jobs | length > 0 and all(.[]; .name == "release-record" or .conclusion == "success")' >/dev/null; then
            printf '%s\n' "$id"
            return 0
        fi
    done
}

# release_ci_require_full <repo> <sha>: waits for ci.yml runs of <sha> still
# going; if none of its successful runs ran every job, dispatches a full run
# on master (whose head <sha> must be) and waits for it. Returns 0 once a
# full run passed.
release_ci_require_full() {
    local repo="$1" sha="$2" active prev run
    active="$(gh_retry api "repos/$repo/actions/workflows/ci.yml/runs?head_sha=$sha&per_page=50" \
        --jq '[.workflow_runs[] | select(.status != "completed") | .id] | max // empty')"
    if [ -n "$active" ]; then
        echo "==> ci.yml is still running on $sha"
        release_wait_run "$repo" "$active" || true
    fi
    run="$(release_ci_full_run "$repo" "$sha")"
    if [ -n "$run" ]; then
        echo "==> ci.yml ran every job on $sha and passed: $(release_run_url "$repo" "$run")"
        return 0
    fi
    echo "==> No ci.yml run of $sha ran every job (a push skips jobs whose inputs did not change); dispatching a full run"
    prev="$(release_latest_run_id "$repo" ci.yml)"
    gh workflow run ci.yml -R "$repo" --ref master -f full=true ||
        echo "!! the dispatch call failed; looking for a run it may have started anyway" >&2
    run="$(release_find_new_run "$repo" ci.yml "$sha" workflow_dispatch "$prev")"
    [ -n "$run" ] || { echo "!! no full ci.yml run of $sha appeared; if master moved, qualify its new head" >&2; return 1; }
    release_wait_run "$repo" "$run" || return 1
    [ -n "$(release_ci_full_run "$repo" "$sha")" ]
}

# release_run_dispatch <repo> <run-id> [<display-title>]: what a release.yml
# dispatch was for, as "qualification vX.Y.Z" or "publication vX.Y.Z";
# nothing for a tag build or when it cannot be told (yet). release.yml's
# run-name says it ("Qualify vX.Y.Z", "Publish vX.Y.Z"). A run from before
# the run-name is read from its publication-inputs job's log, which shows
# both inputs once that job has finished. Never from timing or from which
# jobs are pending: a publication run's skipped jobs look pending at first.
release_run_dispatch() {
    local repo="$1" run="$2" title="${3-}" job log qualification publication version
    if [ $# -lt 3 ]; then
        title="$(gh_retry api "repos/$repo/actions/runs/$run" --jq '.display_title // ""')" || return 0
    fi
    version='v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)'
    if [[ "$title" =~ ^Qualify\ ($version)$ ]]; then echo "qualification ${BASH_REMATCH[1]}"; return 0; fi
    if [[ "$title" =~ ^Publish\ ($version)$ ]]; then echo "publication ${BASH_REMATCH[1]}"; return 0; fi
    job="$(gh_retry api "repos/$repo/actions/runs/$run/jobs?per_page=100" \
        --jq '[.jobs[] | select(.name == "publication-inputs" and .status == "completed")][0].id // empty')" || return 0
    [ -n "$job" ] || return 0
    log="$(gh_retry api --allow-escape-sequences "repos/$repo/actions/jobs/$job/logs" | sed $'s/\x1b\\[[0-9;]*m//g')" || return 0
    qualification="$(sed -n -E 's/^[^ ]+ +QUALIFICATION: *([^ ]*) *$/\1/p' <<<"$log" | sort -u)"
    publication="$(sed -n -E 's/^[^ ]+ +PUBLICATION: *([^ ]*) *$/\1/p' <<<"$log" | sort -u)"
    if [[ "$qualification" =~ ^$version$ ]] && [ -z "$publication" ]; then echo "qualification $qualification"; return 0; fi
    if [[ "$publication" =~ ^$version$ ]] && [ -z "$qualification" ]; then echo "publication $publication"; return 0; fi
    return 0
}

# release_await_dispatch <repo> <run-id> [<display-title>]: release_run_dispatch,
# asked again while it cannot tell yet. GitHub lists a just-dispatched run
# before it fills in the run's title from release.yml's run-name, and the
# publication-inputs job that tells an older run has not finished then
# either. Polls every RELEASE_PURPOSE_POLL (5s) for up to
# RELEASE_PURPOSE_WAIT (120s), saying once on stderr that it waits. Prints
# the purpose, or nothing when it still cannot be told.
release_await_dispatch() {
    local repo="$1" run="$2" purpose start now said=""
    if [ $# -ge 3 ]; then
        purpose="$(release_run_dispatch "$repo" "$run" "$3")"
    else
        purpose="$(release_run_dispatch "$repo" "$run")"
    fi
    start="$(date +%s)"
    while [ -z "$purpose" ]; do
        now="$(date +%s)"
        [ $((now - start)) -lt "$RELEASE_PURPOSE_WAIT" ] || break
        if [ -z "$said" ]; then
            echo "    (run $run has no title yet; waiting up to ${RELEASE_PURPOSE_WAIT}s for GitHub to show what it is for)" >&2
            said=1
        fi
        sleep "$RELEASE_PURPOSE_POLL"
        purpose="$(release_run_dispatch "$repo" "$run")"
    done
    [ -z "$purpose" ] || printf '%s\n' "$purpose"
}

# release_qualification_runs <repo> <sha> <tag>: the release.yml dispatches
# of <sha> that qualify <tag>, newest first, one "<id> <status> <conclusion>"
# line each. A publication run, or a run whose purpose cannot be told yet,
# is never one.
release_qualification_runs() {
    local repo="$1" sha="$2" tag="$3" id status conclusion title
    gh_retry api "repos/$repo/actions/workflows/release.yml/runs?event=workflow_dispatch&head_sha=$sha&per_page=50" \
        --jq '.workflow_runs[] | [.id, .status, (.conclusion // "none"), (.display_title // "")] | @tsv' |
        while IFS=$'\t' read -r id status conclusion title; do
            [ "$(release_run_dispatch "$repo" "$id" "$title")" = "qualification $tag" ] || continue
            printf '%s %s %s\n' "$id" "$status" "$conclusion"
        done
}

# release_publication_run <repo> <sha> <tag>: the release.yml publication
# of <tag> at master <sha> that a rerun of scripts/release_publish.sh takes up
# rather than dispatching another, as "<id> <status> <conclusion>": one not
# completed, whatever its status (queued, in_progress, waiting for the
# release-publication approval, pending behind another run of the release
# concurrency group, requested) and however old it is; else the newest that
# succeeded. Of several still going (dispatched again by an earlier version
# of the script), the oldest: it holds the concurrency group, the others
# wait behind it and each asks for an approval of its own; they are named on
# stderr. Nothing when every one concluded otherwise (failed, cancelled) or
# there is none: then a dispatch is due. The feed a publication goes to is
# its record's policy at <sha>, so the same commit means the same feed. A run
# of <sha> still going whose purpose GitHub does not show yet is waited for
# (release_await_dispatch); if it still cannot be told, or the runs cannot be
# listed, this fails: dispatching then could duplicate a publication.
release_publication_run() {
    local repo="$1" sha="$2" tag="$3" runs id status conclusion title purpose active="" others="" succeeded=""
    runs="$(gh_retry api "repos/$repo/actions/workflows/release.yml/runs?event=workflow_dispatch&head_sha=$sha&per_page=50" \
        --jq '.workflow_runs[] | select(.head_branch == "master") | [.id, .status, (.conclusion // "none"), (.display_title // "")] | @tsv')" || {
        echo "!! could not list the release.yml dispatches of $sha" >&2
        return 1
    }
    # Newest first, as GitHub lists them.
    while IFS=$'\t' read -r id status conclusion title; do
        [ -n "$id" ] || continue
        if [ "$status" = completed ]; then
            [ -z "$succeeded" ] && [ "$conclusion" = success ] || continue
            [ "$(release_run_dispatch "$repo" "$id" "$title" </dev/null)" = "publication $tag" ] || continue
            succeeded="$id $status $conclusion"
            continue
        fi
        purpose="$(release_await_dispatch "$repo" "$id" "$title" </dev/null)"
        if [ -z "$purpose" ]; then
            echo "!! release.yml run $(release_run_url "$repo" "$id") of $sha has not shown what it is for yet; rerun in a minute" >&2
            return 1
        fi
        [ "$purpose" = "publication $tag" ] || continue
        [ -z "$active" ] || others="$others ${active%% *}"
        active="$id $status $conclusion"
    done <<<"$runs"
    if [ -n "$active" ]; then
        [ -z "$others" ] || echo "    (more publication runs of $tag from $sha are going:$others; taking up the oldest, ${active%% *}. Cancel the others unless wanted: each asks for an approval of its own)" >&2
        printf '%s\n' "$active"
        return 0
    fi
    [ -z "$succeeded" ] || printf '%s\n' "$succeeded"
}

# release_state_file <tag> <name>: where one release step leaves its result
# for the next (task release:all), outside the work tree.
release_state_file() {
    local dir
    dir="$(git rev-parse --path-format=absolute --git-common-dir)/micropod-release"
    mkdir -p "$dir"
    printf '%s/%s.%s\n' "$dir" "$1" "$2"
}
