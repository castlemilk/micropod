#!/bin/sh
# scripts/gates/docker-api/owner.sh — what a job's shell does to its own
# container through its own Docker socket, and the image digest it pins
# after a push. Run inside a container given a family socket
# (-v /var/run/docker.sock), as a Linux runner's job container or a
# Cuttlefish attempt is (label cuttle.kind=attempt).
#
#   owner.sh [REGISTRY]
#
# REGISTRY (host:port of a TLS registry the engine pushes to and this
# container trusts) adds the push checks. One line per check on stdout:
# "id<TAB>ok|fail|noted<TAB>detail". Exit status 1 when a check failed.
#
# dockerd has no such rule: there, `docker rm -f $(docker ps -aq)` in a job
# that holds the host's socket removes the job's own container. On a
# family socket the job's container is listed (a step finds itself with
# `docker ps -aq --no-trunc --filter id=$(hostname)`) but is not stopped,
# killed, restarted, paused, updated, renamed or removed by it: each is a
# 409 that says so, and a batch removes everything else.
set -u
D=docker
P="own$(date +%s)$$"
REG=${1:-}
FAILS=0
W=$(mktemp -d)
line() { printf '%s\t%s\t%s\n' "$1" "$2" "$(printf '%s' "$3" | tr '\t\r\n' '   ' | cut -c1-400)"; }
ok() { line "$1" ok "${2:-}"; }
bad() { FAILS=$((FAILS + 1)) && line "$1" fail "$2"; }
noted() { line "$1" noted "$2"; }
cleanup() {
    $D ps -aq --filter "label=sweep=$P" | xargs -r $D rm -f >/dev/null 2>&1
    rm -rf "$W"
}
trap cleanup EXIT
mk() { $D run -d --label "sweep=$P" alpine:3.20 sleep 600 2>/dev/null; }
full() { $D inspect -f '{{.Id}}' "$1" 2>/dev/null; }
alive() { [ "$($D inspect -f '{{.State.Running}}' "$owner" 2>/dev/null)" = true ]; }

# ---- which container is this job's -----------------------------------------
owner=$($D info --format '{{range .Labels}}{{println .}}{{end}}' 2>/dev/null | sed -n 's/^io\.micropod\.owner=//p')
host=$(hostname)
case $owner in
"$host"?*) ok owner.label "io.micropod.owner=$owner (hostname $host)" ;;
*) bad owner.label "io.micropod.owner='$owner', hostname $host" ;;
esac
self=$($D ps -aq --no-trunc --filter "id=$host" --filter label=cuttle.kind=attempt 2>&1)
if [ -n "$owner" ] && [ "$self" = "$owner" ]; then ok owner.lookup "docker ps -aq --no-trunc --filter id=\$(hostname) --filter label=cuttle.kind=attempt: $self"
else bad owner.lookup "got '$self', want '$owner'"; fi
[ -n "$owner" ] || owner=$(full "$host")

# ---- each form, by full ID, short ID, name and hostname ---------------------
refused() { # ID CMD...: CMD fails with the owner's refusal and the owner still runs
    id=$1
    shift
    "$@" >"$W/$id" 2>&1
    rc=$?
    if [ "$rc" != 0 ] && grep -q 'this Docker socket belongs to' "$W/$id" && alive; then ok "$id" "exit $rc: $(grep -m1 'socket belongs' "$W/$id")"
    else bad "$id" "exit $rc, running $($D inspect -f '{{.State.Running}}' "$owner" 2>&1): $(head -c 300 "$W/$id")"; fi
}
name=$($D inspect -f '{{.Name}}' "$owner" | sed 's#^/##')
short=$(printf '%.12s' "$owner")
refused self.stop $D stop -t 1 "$owner"
refused self.kill $D kill "$short"
refused self.kill-hup $D kill -s HUP "$owner"
refused self.restart $D restart -t 1 "$name"
refused self.pause $D pause "$owner"
refused self.rename $D rename "$owner" "$P-renamed"
refused self.update $D update --memory 8g --cpus 4 "$owner"
refused self.rm-f $D rm -f "$owner"
refused self.rm-f-hostname $D rm -f "$host"
refused self.rm-fv $D rm -fv "$name"
c=$($D inspect -f '{{.Name}} {{.HostConfig.Memory}} {{.State.Running}} {{.State.Paused}} {{.RestartCount}}' "$owner" 2>&1)
case $c in "/$name "*" true false 0") ok self.unchanged "$c" ;; *) bad self.unchanged "$c" ;; esac

# ---- the cleanup idioms: everything else goes, the job stays ------------------
idiom() { # ID SHELL-COMMAND: removes the job's children, refused for the job only
    id=$1
    a=$(mk) b=$(mk)
    s=$($D create --label "sweep=$P" alpine:3.20 true 2>/dev/null)
    sh -c "$2" >"$W/$id" 2>&1
    rc=$?
    n=$(grep -c 'this Docker socket belongs to' "$W/$id")
    left=$($D ps -aq --no-trunc | tr '\n' ' ' | sed 's/ $//')
    if [ "$rc" != 0 ] && [ "$n" = 1 ] && [ "$left" = "$owner" ] && [ -n "$a$b$s" ] && alive; then ok "$id" "exit $rc; 3 children removed, the job's container left, refused once"
    else bad "$id" "exit $rc, refusals $n, left [$left] (owner $owner): $(head -c 300 "$W/$id")"; fi
}
idiom idiom.rm-f-all 'docker rm -f $(docker ps -aq)'
idiom idiom.xargs 'docker ps -aq | xargs docker rm -f'
idiom idiom.rm-fv-all-no-trunc 'docker rm -fv $(docker ps -aq --no-trunc)'
a=$(mk) b=$(mk)
$D stop -t 1 $($D ps -q) >"$W/stop" 2>&1
rc=$?
st=$($D inspect -f '{{.State.Running}}' "$a" "$b" 2>&1 | tr '\n' ' ')
if [ "$rc" != 0 ] && [ "$st" = "false false " ] && alive && grep -q 'this Docker socket belongs to' "$W/stop"; then ok idiom.stop-all "exit $rc; both children stopped, the job's container running"
else bad idiom.stop-all "exit $rc, children running: $st: $(head -c 300 "$W/stop")"; fi
$D kill $($D ps -q) >"$W/kill" 2>&1
rc=$?
if [ "$rc" != 0 ] && alive && grep -q 'this Docker socket belongs to' "$W/kill"; then ok idiom.kill-all "exit $rc; the job's container running"
else bad idiom.kill-all "exit $rc: $(head -c 300 "$W/kill")"; fi
$D container prune -f >"$W/prune" 2>&1
if [ $? = 0 ] && alive && [ -z "$($D ps -aq --filter "label=sweep=$P")" ]; then ok idiom.container-prune "the stopped children went, the job's container running"
else bad idiom.container-prune "$(head -c 300 "$W/prune")"; fi
mk >/dev/null
$D system prune -f >"$W/sprune" 2>&1
if [ $? = 0 ] && alive; then ok idiom.system-prune "the job's container running"; else bad idiom.system-prune "$(head -c 300 "$W/sprune")"; fi
$D ps -aq --filter "label=sweep=$P" | xargs -r $D rm -f >/dev/null 2>&1
case " $($D ps -q --no-trunc | tr '\n' ' ') " in *" $owner "*) ok owner.listed "docker ps still lists the job's container" ;; *) bad owner.listed "docker ps no longer lists $owner" ;; esac

# ---- linux/amd64 from a job ----------------------------------------------------
labels=$($D info --format '{{range .Labels}}{{println .}}{{end}}' 2>/dev/null)
amd=$(printf '%s\n' "$labels" | sed -n 's/^io\.micropod\.amd64=//p')
plats=$(printf '%s\n' "$labels" | sed -n 's/^io\.micropod\.platforms=//p')
mkdir -p "$W/amd" && printf 'FROM alpine:3.20\nRUN uname -m >/arch\n' >"$W/amd/Dockerfile"
if [ -n "$amd" ] && [ "$amd" != unavailable ]; then
    $D build -q --platform linux/amd64 -t "$P-amd64" "$W/amd" >"$W/amdbuild" 2>&1
    got=$($D run --rm --platform linux/amd64 "$P-amd64" sh -c 'echo $(cat /arch) $(uname -m)' 2>&1)
    [ "$got" = "x86_64 x86_64" ] && ok amd64.build-run "io.micropod.amd64=$amd, platforms $plats: built and ran $got" || bad amd64.build-run "$got: $(tail -c 300 "$W/amdbuild")"
    $D rmi "$P-amd64" >/dev/null 2>&1
else
    $D run --rm --platform linux/amd64 alpine:3.20 true >"$W/amdoff" 2>&1
    rc=$?
    if [ "$rc" != 0 ] && grep -q 'micropod.amd64' "$W/amdoff"; then ok amd64.refused "io.micropod.amd64=$amd: $(head -c 300 "$W/amdoff")"; else bad amd64.refused "exit $rc: $(head -c 300 "$W/amdoff")"; fi
fi

# ---- the digest a deploy pins after a push ------------------------------------
if [ -n "$REG" ]; then
    printf 'FROM alpine:3.20\nRUN echo %s >/stamp\n' "$P" >"$W/Dockerfile"
    img="$REG/gate/$P:1"
    repo="$REG/gate/$P"
    $D build -q -t "$img" "$W" >"$W/build" 2>&1 && ok push.build "$img" || bad push.build "$(tail -c 300 "$W/build")"
    before=$($D inspect --format '{{json .RepoDigests}}' "$img" 2>&1)
    $D push "$img" >"$W/push" 2>&1
    rc=$?
    digest=$(sed -n 's/.*: digest: \(sha256:[0-9a-f]\{64\}\) size: [0-9][0-9]*.*/\1/p' "$W/push" | tail -1)
    if [ "$rc" = 0 ] && [ -n "$digest" ]; then ok push.digest-line "$(grep -m1 'digest: sha256' "$W/push")"
    else bad push.digest-line "exit $rc: $(tail -c 300 "$W/push")"; fi
    pinned=$($D inspect --format '{{index .RepoDigests 0}}' "$img" 2>&1)
    all=$($D inspect --format '{{json .RepoDigests}}' "$img" 2>&1)
    if [ -n "$digest" ] && [ "$pinned" = "$repo@$digest" ]; then ok push.repodigests "{{index .RepoDigests 0}} = $pinned (before the push: $before; after: $all)"
    else bad push.repodigests "got '$pinned' (all $all, before the push $before), want '$repo@$digest'"; fi
    m=$($D manifest inspect "$img" 2>&1)
    rc=$?
    mt=$(printf '%s' "$m" | sed -n 's/.*"mediaType": *"\([^"]*\)".*/\1/p' | head -1)
    if [ "$rc" = 0 ] && [ -n "$mt" ]; then ok push.manifest-inspect "docker manifest inspect: $mt"
    else bad push.manifest-inspect "exit $rc: $(printf '%s' "$m" | head -c 300)"; fi
    it=$($D buildx imagetools inspect "$img" 2>&1)
    if [ -n "$digest" ] && printf '%s\n' "$it" | grep -q "^Digest: *$digest"; then ok push.imagetools-inspect "docker buildx imagetools inspect: Digest $digest"
    else bad push.imagetools-inspect "$(printf '%s' "$it" | head -c 300)"; fi
    $D rmi "$img" >/dev/null 2>&1
    $D pull -q "$repo@$digest" >"$W/pull" 2>&1 && ok push.pull-by-digest "$repo@$digest" || bad push.pull-by-digest "$(tail -c 300 "$W/pull")"
    $D tag "$repo@$digest" "$img" >/dev/null 2>&1
    pulled=$($D inspect --format '{{index .RepoDigests 0}}' "$img" 2>&1)
    [ "$pulled" = "$repo@$digest" ] && ok push.repodigests-after-pull "$pulled" || bad push.repodigests-after-pull "got '$pulled'"
    # A second tag of the same image (a deploy that tags :sha and :latest).
    $D tag "$img" "$repo:latest" >/dev/null 2>&1
    $D push -q "$repo:latest" >"$W/push2" 2>&1
    both=$($D inspect --format '{{json .RepoDigests}}' "$img" 2>&1)
    case $both in "[\"$repo@$digest\"]") ok push.second-tag "$both" ;; *) noted push.second-tag "$both" ;; esac
    # The pull of a tag from a registry, then retag and push of that pulled
    # multi-platform image (only the host platform's manifest is local).
    $D pull -q alpine:3.20 >/dev/null 2>&1
    hub=$($D inspect --format '{{json .RepoDigests}}' alpine:3.20 2>&1)
    case $hub in *alpine@sha256:*) ok pull.repodigests "alpine:3.20: $hub" ;; *) bad pull.repodigests "alpine:3.20: $hub" ;; esac
    retag="$REG/gate/$P-retag:3.20"
    $D tag alpine:3.20 "$retag" >/dev/null 2>&1
    $D push "$retag" >"$W/retag-push" 2>&1
    rc=$?
    rdig=$(sed -n 's/.*: digest: \(sha256:[0-9a-f]\{64\}\) size: [0-9][0-9]*.*/\1/p' "$W/retag-push" | tail -1)
    if [ "$rc" = 0 ] && [ -n "$rdig" ]; then
        $D rmi "$retag" >/dev/null 2>&1
        if $D pull -q "$REG/gate/$P-retag@$rdig" >"$W/retag-pull" 2>&1; then
            ok push.retagged-pulled "$REG/gate/$P-retag@$rdig"
            $D rmi "$REG/gate/$P-retag@$rdig" >/dev/null 2>&1
        else
            bad push.retagged-pulled "pushed $rdig but pull-by-digest failed: $(tail -c 200 "$W/retag-pull")"
        fi
    else
        bad push.retagged-pulled "exit $rc: $(tail -c 300 "$W/retag-push")"
        $D rmi "$retag" >/dev/null 2>&1
    fi
    # BuildKit's own push, and what it records.
    att="$REG/gate/$P-att:1"
    $D buildx build -q --provenance=mode=min -t "$att" --push "$W" >"$W/att" 2>&1
    rc=$?
    adig=$($D buildx imagetools inspect "$att" 2>/dev/null | sed -n 's/^Digest: *\(sha256:[0-9a-f]\{64\}\).*/\1/p' | head -1)
    noted push.buildx-push-provenance "exit $rc ($(tail -c 200 "$W/att" | tr '\n' ' ')); the registry holds $adig; $($D buildx imagetools inspect "$att" 2>&1 | grep -c 'Platform:') platform entries"
    # The same build again under another tag, as a re-run or another job
    # does on a shared store: BuildKit's cache gives the same image config,
    # a new provenance attestation another index. Its RepoDigests are its
    # own target's, and the one pinned after its push is the one pushed.
    again="$REG/gate/$P-again"
    $D build -q -t "$again:1" "$W" >"$W/again" 2>&1
    sameid=no
    [ "$($D inspect -f '{{.Id}}' "$again:1" 2>&1)" = "$($D inspect -f '{{.Id}}' "$img" 2>&1)" ] && sameid=yes
    $D push "$again:1" >"$W/push3" 2>&1
    rc=$?
    gdig=$(sed -n 's/.*: digest: \(sha256:[0-9a-f]\{64\}\) size: [0-9][0-9]*.*/\1/p' "$W/push3" | tail -1)
    gpin=$($D inspect --format '{{index .RepoDigests 0}}' "$again:1" 2>&1)
    gall=$($D inspect --format '{{json .RepoDigests}}' "$again:1" 2>&1)
    if [ "$rc" = 0 ] && [ -n "$gdig" ] && [ "$gpin" = "$again@$gdig" ]; then
        case $gall in *"$digest"*) bad push.rebuild-repodigests "the rebuild lists the first build's digest: $gall" ;; *) ok push.rebuild-repodigests "same image ID as the first build: $sameid; pinned $gpin; all $gall" ;; esac
    else bad push.rebuild-repodigests "exit $rc, pushed $gdig, pinned '$gpin' (all $gall), same image ID: $sameid"; fi
    $D rmi "$img" "$repo:latest" "$att" "$again:1" >/dev/null 2>&1
fi

[ "$FAILS" = 0 ]
