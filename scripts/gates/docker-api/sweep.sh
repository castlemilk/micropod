#!/bin/sh
# scripts/gates/docker-api/sweep.sh — the Docker CLI and compose operations
# CI jobs use, against one Docker engine, each with what dockerd answers.
#
#   sweep.sh OUT_DIR [LABEL]
#
# DOCKER_HOST names the engine (a machine's socket, or /var/run/docker.sock
# inside a container given a family socket). POSIX sh, so it runs inside
# docker:28-cli as well as on the Mac. Every check writes one line to
# OUT_DIR/sweep.tsv:
#
#   id  verdict  expect  exit  message
#
# verdict is pass (dockerd's answer), fail (an answer dockerd would not
# give: a 4xx/5xx it would not, or a wrong result), refused (a named refusal
# this engine gives on purpose, matched by its text) or noted (recorded
# only: another piece of work owns it, or dockerd's answer depends on the
# daemon's configuration). The engine's message is the first line of the
# command's output that says why.
#
# SWEEP_WORKDIR: where the compose project, Dockerfile and files live (a
# directory the engine can bind, for the compose secret; default a mktemp
# directory). SWEEP_SKIP: space-separated check-id prefixes to leave out.
# Exit status 0 when nothing failed, 1 otherwise.
set -u
OUT=${1:?usage: sweep.sh OUT_DIR [LABEL]}
LABEL=${2:-sweep}
D=${SWEEP_DOCKER:-docker}
I=${SWEEP_IMAGE:-alpine:3.20}
P="sw$(date +%s)$$"
mkdir -p "$OUT" || exit 2
W=${SWEEP_WORKDIR:-$(mktemp -d)}
mkdir -p "$W/logs" "$W/rows" || exit 2
R="$OUT/sweep.tsv"
: >"$R"
FAILS=0
SWEEP_JOBS=${SWEEP_JOBS:-6}
BG_SEQ=0
BG_RUNNING=0
BG_PIDS=""

say() { printf '%s %s: %s\n' "$(date +%H:%M:%S)" "$LABEL" "$*"; }
skipped() {
    for s in ${SWEEP_SKIP:-}; do case $1 in "$s"*) return 0 ;; esac; done
    return 1
}
why() { # the line of a command's output that says why it failed
    grep -m1 -E 'Error response from daemon|[Ee]rror|denied|unsupported|unavailable|not (available|supported|implemented)|refused|invalid|cannot|failed' "$1" 2>/dev/null | tr '\t' ' ' | cut -c1-400
}
row() { # id verdict expect exit message
    printf '%s\t%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" "$(printf '%s' "$5" | tr '\t\n' '  ' | cut -c1-400)" >>"$R"
    case $2 in
    fail) FAILS=$((FAILS + 1)) && say "FAIL $1: $5" ;;
    refused) say "refused $1: $5" ;;
    noted) say "noted $1 (exit $4): $5" ;;
    *) say "ok   $1" ;;
    esac
}
# t ID EXPECT CMD...: run CMD; EXPECT is ok (exit 0), err (dockerd refuses
# too: any non-zero exit), refuse:TEXT (a named refusal containing TEXT) or
# note (recorded only).
t() {
    id=$1 expect=$2
    shift 2
    skipped "$id" && return 0
    "$@" >"$W/logs/$id" 2>&1
    rc=$?
    msg=$(why "$W/logs/$id")
    [ -n "$msg" ] || msg=$(head -c 300 "$W/logs/$id" | tr '\n' ' ')
    case $expect in
    ok) if [ "$rc" = 0 ]; then row "$id" pass ok 0 ""; else row "$id" fail ok "$rc" "$msg"; fi ;;
    err) if [ "$rc" != 0 ]; then row "$id" pass err "$rc" "$msg"; else row "$id" fail err 0 "dockerd refuses this; the engine accepted it"; fi ;;
    refuse:*)
        if [ "$rc" != 0 ] && grep -q -i -F -- "${expect#refuse:}" "$W/logs/$id"; then row "$id" refused "$expect" "$rc" "$msg"
        else row "$id" fail "$expect" "$rc" "${msg:-accepted}"; fi ;;
    note) row "$id" noted note "$rc" "$msg" ;;
    esac
    return "$rc"
}
# c ID GOT WANT: a result dockerd would give.
c() {
    skipped "$1" && return 0
    if [ "$2" = "$3" ]; then row "$1" pass "$3" 0 ""; else row "$1" fail "$3" 1 "got '$2'"; fi
}
# n ID GOT WANT: a result recorded, compared, never failed (noted).
n() {
    skipped "$1" && return 0
    if [ "$2" = "$3" ]; then row "$1" pass "$3" 0 ""; else row "$1" noted "$3" 1 "got '$2'"; fi
}
# Bounded POSIX-sh parallel check helpers: each background check writes a
# sequenced TSV row under $W/rows/ and bg_wait merges them in deterministic
# order so sweep.tsv output stays ordered and race-free while running 4-6x faster.
bg_flush_one() {
    if [ -n "$BG_PIDS" ]; then
        first_pid=${BG_PIDS%% *}
        rest_pids=${BG_PIDS#"$first_pid"}
        rest_pids=${rest_pids# }
        wait "$first_pid" 2>/dev/null || true
        BG_PIDS=$rest_pids
        BG_RUNNING=$((BG_RUNNING - 1))
    fi
}
bg_throttle() {
    while [ "$BG_RUNNING" -ge "$SWEEP_JOBS" ]; do
        bg_flush_one
    done
}
bg_t() {
    id=$1 expect=$2
    shift 2
    skipped "$id" && return 0
    bg_throttle
    BG_SEQ=$((BG_SEQ + 1))
    seq_tag=$(printf '%04d' "$BG_SEQ")
    rf="$W/rows/${seq_tag}_${id}.row"
    (
        "$@" >"$W/logs/$id" 2>&1
        rc=$?
        msg=$(why "$W/logs/$id")
        [ -n "$msg" ] || msg=$(head -c 300 "$W/logs/$id" | tr '\n' ' ')
        case $expect in
        ok) if [ "$rc" = 0 ]; then v=pass; e=0; m=""; else v=fail; e=$rc; m=$msg; fi ;;
        err) if [ "$rc" != 0 ]; then v=pass; e=$rc; m=$msg; else v=fail; e=0; m="dockerd refuses this; the engine accepted it"; fi ;;
        refuse:*)
            if [ "$rc" != 0 ] && grep -q -i -F -- "${expect#refuse:}" "$W/logs/$id"; then v=refused; e=$rc; m=$msg
            else v=fail; e=$rc; m=${msg:-accepted}; fi ;;
        note) v=noted; e=$rc; m=$msg ;;
        esac
        printf '%s\t%s\t%s\t%s\t%s\n' "$id" "$v" "$expect" "$e" "$(printf '%s' "$m" | tr '\t\n' '  ' | cut -c1-400)" >"$rf"
    ) &
    BG_PIDS="${BG_PIDS:+$BG_PIDS }$!"
    BG_RUNNING=$((BG_RUNNING + 1))
}
bg_c_cmd() { # ID WANT CMD... (runs CMD through `out` in parallel and compares to WANT)
    id=$1 want=$2
    shift 2
    skipped "$id" && return 0
    bg_throttle
    BG_SEQ=$((BG_SEQ + 1))
    seq_tag=$(printf '%04d' "$BG_SEQ")
    rf="$W/rows/${seq_tag}_${id}.row"
    (
        got=$(out "$@")
        if [ "$got" = "$want" ]; then
            printf '%s\tpass\t%s\t0\t\n' "$id" "$want" >"$rf"
        else
            printf '%s\tfail\t%s\t1\t%s\n' "$id" "$want" "$(printf "got '%s'" "$got" | tr '\t\n' '  ' | cut -c1-400)" >"$rf"
        fi
    ) &
    BG_PIDS="${BG_PIDS:+$BG_PIDS }$!"
    BG_RUNNING=$((BG_RUNNING + 1))
}
bg_wait() {
    for p in $BG_PIDS; do
        wait "$p" 2>/dev/null || true
    done
    BG_PIDS=""
    BG_RUNNING=0
    for rf in "$W/rows"/*.row; do
        [ -f "$rf" ] || continue
        IFS='	' read -r rid rv re rrc rmsg <"$rf"
        row "$rid" "$rv" "$re" "$rrc" "$rmsg"
        rm -f "$rf"
    done
}
raw() { "$@" 2>&1 | tr -d '\r'; }
out() { "$@" 2>&1 | tr -d '\r' | sed -e 's/[[:space:]]*$//' | tr '\n' ' ' | sed -e 's/ $//'; }
within() { # SECONDS CMD...: CMD's exit code, or a signal's once SECONDS pass
    secs=$1
    shift
    "$@" &
    pid=$!
    (sleep "$secs" && kill "$pid" 2>/dev/null) &
    guard=$!
    wait "$pid"
    rc=$?
    kill "$guard" 2>/dev/null
    return "$rc"
}
eventually() { # SECONDS WANT CMD...: CMD's output, once it is WANT or the time is up
    secs=$1 want=$2
    shift 2
    i=0
    while :; do
        got=$(out "$@")
        [ "$got" = "$want" ] && break
        i=$((i + 1))
        [ "$i" -ge $((secs * 4)) ] && break
        sleep 0.25
    done
    printf '%s' "$got"
}

cleanup() {
    $D ps -aq --filter "label=sweep=$P" | xargs -r $D rm -f >/dev/null 2>&1
    $D compose -p "${P}c" -f "$W/compose/compose.yaml" --profile debug --profile wait down -v --remove-orphans -t 1 >/dev/null 2>&1
    $D network ls -q --filter "label=sweep=$P" | xargs -r $D network rm >/dev/null 2>&1
    $D volume ls -q --filter "label=sweep=$P" | xargs -r $D volume rm -f >/dev/null 2>&1
    $D image ls -q --filter "reference=$P-*" | xargs -r $D image rm -f >/dev/null 2>&1
}
trap cleanup EXIT
L="--label sweep=$P"

say "engine $($D version --format '{{.Server.Version}} API {{.Server.APIVersion}} ({{.Server.GitCommit}})' 2>&1); client $($D version --format '{{.Client.Version}}' 2>&1); compose $($D compose version --short 2>&1)"

# ---- system ------------------------------------------------------------
t sys.version ok $D version
t sys.info ok $D info
t sys.info.format ok $D info --format '{{.NCPU}} {{.MemTotal}} {{.OperatingSystem}} {{.Architecture}}'
n sys.info.security-options "$(out $D info --format '{{json .SecurityOptions}}')" '["name=seccomp,profile=builtin","name=no-new-privileges","name=cgroupns"]'
t sys.df ok $D system df
t sys.df.verbose ok $D system df -v
since=$(date +%s)

# ---- images ------------------------------------------------------------
bg_t img.pull ok $D pull -q "$I"
bg_t img.pull.busybox ok $D pull -q busybox:1.36
bg_t img.pull.redis ok $D pull -q redis:7-alpine
bg_t img.pull.digest ok $D pull -q alpine@sha256:beefdbd8a1da6d2915566fde36db9db0b524eb737fc57cd1367effd16dc0d06d
bg_t img.pull.amd64 note $D pull -q --platform linux/amd64 "$I"
bg_wait
t img.tag ok $D tag "$I" "$P-img:1"
c img.inspect "$(out $D image inspect --format '{{.Os}} {{len .RootFS.Layers}}' "$P-img:1") $(out $D image inspect --format '{{json .RepoTags}}' "$P-img:1" | grep -c "$P-img:1\"")" "linux 1 1"
c img.inspect.config "$(out $D image inspect --format '{{json .Config.Cmd}}' "$I")" '["/bin/sh"]'
t img.history ok $D history "$I"
c img.ls.reference "$(out $D image ls -q --filter "reference=$P-img")" "$(out $D image inspect -f '{{slice .Id 7 19}}' "$P-img:1")"
t img.save ok $D save -o "$W/img.tar" "$P-img:1"
t img.rmi ok $D image rm "$P-img:1"
t img.load ok $D load -i "$W/img.tar"
c img.load.tag "$(out $D image inspect -f '{{json .RepoTags}}' "$P-img:1" | grep -c "$P-img:1\"")" 1
t img.save.pipe ok sh -c "$D save $P-img:1 | $D load"
mkdir -p "$W/build"
cat >"$W/build/Dockerfile" <<'EOF'
FROM alpine:3.20 AS base
ARG GREETING=hello
ENV GREETING=$GREETING
LABEL org.example.sweep=yes
RUN echo "$GREETING" > /greeting
HEALTHCHECK --interval=1s --timeout=2s --retries=3 CMD test -f /greeting
FROM base AS final
CMD ["cat", "/greeting"]
EOF
t img.build ok $D build -q -t "$P-built:1" --build-arg GREETING=built --target final "$W/build"
c img.build.run "$(out $D run --rm $L "$P-built:1")" built
c img.build.label "$(out $D image inspect -f '{{index .Config.Labels "org.example.sweep"}}' "$P-built:1")" yes
c img.ls.labels "$(out $D image ls --format '{{.ID}}' --filter "label=org.example.sweep=yes" | grep -c "$(out $D image inspect -f '{{slice .Id 7 19}}' "$P-built:1")")" 1
t img.prune ok $D image prune -f
t img.prune.filter ok $D image prune -af --filter "label=org.example.none=$P"

# ---- run: options CI jobs pass (batched in parallel for speed) -------------
printf 'FROM_FILE=yes\n' >"$W/env.list"
bg_c_cmd run.echo hi $D run --rm $L "$I" echo hi
bg_c_cmd run.stdin piped sh -c "echo piped | $D run --rm -i $L $I cat"
bg_c_cmd run.tty tty $D run --rm -t $L "$I" echo tty
bg_c_cmd run.attach-stdout out $D run --rm -a stdout $L "$I" sh -c 'echo out; echo err >&2'
bg_c_cmd run.exit-code 3 sh -c "$D run --rm $L $I sh -c 'exit 3' >/dev/null 2>&1; echo \$?"
bg_c_cmd run.env 1 $D run --rm -e A=1 -e B $L "$I" sh -c 'echo $A'
bg_c_cmd run.env-file yes $D run --rm --env-file "$W/env.list" $L "$I" sh -c 'echo $FROM_FILE'
bg_c_cmd run.workdir /tmp $D run --rm -w /tmp $L "$I" pwd
bg_c_cmd run.entrypoint ep $D run --rm --entrypoint echo $L "$I" ep
bg_c_cmd run.hostname "sweep-host sweep-host 1" $D run --rm --hostname sweep-host $L "$I" sh -c 'hostname; cat /etc/hostname; grep -c sweep-host /etc/hosts'
bg_c_cmd run.user 1000 $D run --rm --user 1000:1000 $L "$I" id -u
bg_c_cmd run.user-name nobody $D run --rm --user nobody $L "$I" id -un
bg_c_cmd run.read-only refused $D run --rm --read-only $L "$I" sh -c 'touch /x 2>/dev/null && echo wrote || echo refused'
bg_c_cmd run.tmpfs 8192 $D run --rm --tmpfs /scratch:size=8m $L "$I" sh -c 'df -k /scratch | tail -1 | awk "{print \$2}"'
bg_c_cmd run.mount-tmpfs 4096 $D run --rm --mount type=tmpfs,target=/t,tmpfs-size=4m $L "$I" sh -c 'df -k /t | tail -1 | awk "{print \$2}"'
bg_c_cmd run.ulimit "1024 2048" $D run --rm --ulimit nofile=1024:2048 $L "$I" sh -c 'ulimit -n; ulimit -Hn'
bg_c_cmd run.limits "67108864 50000 100000 100" $D run --rm --memory 64m --cpus 0.5 --pids-limit 100 $L "$I" sh -c 'cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/cpu.max /sys/fs/cgroup/pids.max'
bg_c_cmd run.cap-drop 0000000000000000 $D run --rm --cap-drop ALL $L "$I" sh -c 'grep CapEff /proc/self/status | cut -f2'
bg_t run.cap-drop-single ok $D run --rm --cap-drop CHOWN $L "$I" true
bg_t run.pids-unlimited ok $D run --rm --pids-limit -1 $L "$I" true
bg_c_cmd run.add-host 10.1.2.3 $D run --rm --add-host sweep.example:10.1.2.3 $L "$I" sh -c 'grep sweep.example /etc/hosts | cut -f1 -d" " | cut -f1'
bg_t run.add-host-gateway ok $D run --rm --add-host host.docker.internal:host-gateway $L "$I" grep host.docker.internal /etc/hosts
bg_c_cmd run.dns "nameserver 192.0.2.53 search sweep.example options ndots:3" $D run --rm --dns 192.0.2.53 --dns-search sweep.example --dns-option ndots:3 $L "$I" sh -c 'grep -E "^(nameserver|search|options)" /etc/resolv.conf | tr "\n" " "'
bg_c_cmd run.shm-size 131072 $D run --rm --shm-size 128m $L "$I" sh -c 'df -k /dev/shm | tail -1 | awk "{print \$2}"'
bg_c_cmd run.shm-default 65536 $D run --rm $L "$I" sh -c 'df -k /dev/shm | tail -1 | awk "{print \$2}"'
bg_c_cmd run.init docker-init $D run --rm --init $L "$I" sh -c 'cat /proc/1/comm'
bg_c_cmd run.init-reaps 0 $D run --rm --init $L "$I" sh -c 'sh -c "sleep 0.1 &" ; sleep 0.3; ps -o stat= | grep -c Z'
bg_t run.log-opt ok $D run --rm --log-opt max-size=10m $L "$I" true
bg_t run.log-driver-none ok $D run --rm --log-driver none $L "$I" true
bg_t run.anon-volume ok $D run --rm -v /data $L "$I" sh -c 'touch /data/x'
bg_c_cmd run.sysctl 0 $D run --rm --sysctl net.ipv4.ip_unprivileged_port_start=0 $L "$I" cat /proc/sys/net/ipv4/ip_unprivileged_port_start
bg_c_cmd run.sysctl.somaxconn 4096 $D run --rm --sysctl net.core.somaxconn=4096 $L "$I" cat /proc/sys/net/core/somaxconn
bg_t run.oom-score note $D run --rm --oom-score-adj 100 $L "$I" true
bg_t run.group-add ok $D run --rm --group-add 1234 $L "$I" id -G
bg_t run.cidfile ok $D run --rm --cidfile "$W/cid" $L "$I" true
bg_t run.gpus note $D run --rm --gpus all $L "$I" true
bg_t run.platform note $D run --rm --platform linux/amd64 $L "$I" uname -m
bg_wait

HN=$($D run -d $L "$I" sleep 300 2>/dev/null)
c run.hostname-default "$(out $D exec "$HN" hostname)" "$(printf '%s' "$HN" | cut -c1-12)"
c run.hostname-resolves "$(out $D exec "$HN" sh -c 'getent hosts $(hostname) | wc -l')" 1
t run.log-driver-none.create ok $D run -d --name "$P-nolog" --log-driver none $L "$I" true
$D wait "$P-nolog" >/dev/null 2>&1
t run.log-driver-none.logs err $D logs "$P-nolog"
t run.stop-signal ok $D run -d --name "$P-sig" --stop-signal SIGINT --stop-timeout 3 $L "$I" sleep 300
c run.stop-signal.inspect "$(out $D inspect -f '{{.Config.StopSignal}} {{.Config.StopTimeout}}' "$P-sig")" "SIGINT 3"
t run.stop-signal.stop ok $D stop "$P-sig"
t run.label ok $D run -d --name "$P-l1" --label team=ci $L "$I" sleep 300
c run.label.filter "$(out $D ps -q --filter label=team=ci --filter "label=sweep=$P")" "$(out $D inspect -f '{{slice .Id 0 12}}' "$P-l1")"
AV=$($D create -v /anon-data $L "$I" true 2>/dev/null)
AVN=$($D inspect -f '{{range .Mounts}}{{if eq .Destination "/anon-data"}}{{.Name}}{{end}}{{end}}' "$AV" 2>/dev/null)
c run.anon-volume.named "$(printf '%s' "$AVN" | grep -c -E '^[0-9a-f]{64}$')" 1
t run.anon-volume.rm-v ok $D rm -v "$AV"
c run.anon-volume.gone "$($D volume inspect "$AVN" >/dev/null 2>&1; echo $?)" 1
t run.named-volume ok $D run --rm -v "$P-vol0:/v" $L "$I" sh -c 'echo kept > /v/f'
c run.named-volume.kept "$(out $D run --rm -v "$P-vol0:/v" $L "$I" cat /v/f)" kept
t run.mount-volume ok $D run --rm --mount "type=volume,source=$P-vol0,target=/m" $L "$I" cat /m/f
t run.volumes-from.src ok $D create --name "$P-vf" -v "$P-vol0:/shared" $L "$I" true
c run.volumes-from "$(out $D run --rm --volumes-from "$P-vf" $L "$I" cat /shared/f)" kept
t run.link.target ok $D run -d --name "$P-linked" $L "$I" sleep 300
t run.link ok $D run --rm --link "$P-linked:peer" $L "$I" sh -c 'getent hosts peer'
t run.publish note $D run -d --name "$P-pub" -p 127.0.0.1::80 -p 8080 $L nginx:alpine
n run.port "$(out $D port "$P-pub" 80/tcp | cut -d: -f1)" 127.0.0.1
t run.publish.wildcard ok $D run -d --name "$P-pub0" -p 0.0.0.0::80 $L nginx:alpine
c run.port.wildcard "$(out $D port "$P-pub0" 80/tcp | cut -d: -f1)" 127.0.0.1
t run.pull-always ok $D run --rm --pull=always $L "$I" true
t run.restart.unless-stopped ok $D run -d --name "$P-rs" --restart unless-stopped $L "$I" sleep 300
c run.restart.policy "$(out $D inspect -f '{{.HostConfig.RestartPolicy.Name}}' "$P-rs")" unless-stopped
t run.restart.on-failure ok $D run -d --name "$P-rf" --restart on-failure:2 $L "$I" sh -c 'sleep 0.3; exit 1'
c run.restart.on-failure.count "$(eventually 20 '2 exited' $D inspect -f '{{.RestartCount}} {{.State.Status}}' "$P-rf")" "2 exited"
t run.restart.always ok $D run -d --name "$P-ra" --restart always $L "$I" sh -c 'sleep 0.3; exit 0'
c run.restart.always.restarts "$(eventually 15 yes sh -c "test \$($D inspect -f '{{.RestartCount}}' $P-ra) -ge 2 && echo yes")" yes
t run.restart.always.stop ok $D stop -t 1 "$P-ra"
c run.restart.always.stopped "$(sleep 0.5; out $D inspect -f '{{.State.Status}}' "$P-ra")" exited
c run.health "$(eventually 20 healthy $D inspect -f '{{.State.Health.Status}}' "$(out $D run -d $L "$P-built:1" sleep 300)")" healthy
t run.health-cmd ok $D run -d --name "$P-hc" --health-cmd 'exit 1' --health-interval 1s --health-retries 1 $L "$I" sleep 300
c run.health.unhealthy "$(eventually 15 unhealthy $D inspect -f '{{.State.Health.Status}}' "$P-hc")" unhealthy
c run.health.log "$(out $D inspect -f '{{(index .State.Health.Log 0).ExitCode}}' "$P-hc")" 1
c ps.filter.health "$(out $D ps -q --filter health=unhealthy --filter "label=sweep=$P")" "$(out $D inspect -f '{{slice .Id 0 12}}' "$P-hc")"
# Refused on a shared kernel: each with its named reason (in parallel).
bg_t run.privileged refuse:privileged $D run --rm --privileged $L "$I" true
bg_t run.cap-add refuse:cap-add $D run --rm --cap-add NET_ADMIN $L "$I" true
bg_t run.pid-host refuse:--pid=host $D run --rm --pid host $L "$I" true
bg_t run.net-host refuse:host $D run --rm --network host $L "$I" true
bg_t run.ipc-host refuse:ipc $D run --rm --ipc host $L "$I" true
bg_t run.uts-host refuse:uts $D run --rm --uts host $L "$I" true
bg_t run.userns-host refuse:userns $D run --rm --userns host $L "$I" true
bg_t run.device refuse:device $D run --rm --device /dev/fuse $L "$I" true
bg_t run.security-opt refuse:security-opt $D run --rm --security-opt seccomp=unconfined $L "$I" true
bg_t run.cgroupns-host refuse:cgroupns $D run --rm --cgroupns host $L "$I" true
bg_t run.cgroup-parent refuse:cgroup-parent $D run --rm --cgroup-parent /other $L "$I" true
bg_wait

# ---- lifecycle --------------------------------------------------------------
C="$P-life"
t life.create ok $D create --name "$C" $L "$I" sleep 300
t life.start ok $D start "$C"
c life.running "$(out $D inspect -f '{{.State.Running}}' "$C")" true
t life.stop ok $D stop -t 1 "$C"
t life.stop.idempotent ok $D stop -t 1 "$C"
t life.kill.stopped err $D kill "$C"
t life.start-again ok $D start "$C"
t life.restart ok $D restart -t 1 "$C"
t life.pause ok $D pause "$C"
c life.paused "$(out $D inspect -f '{{.State.Status}} {{.State.Paused}}' "$C")" "paused true"
c info.paused "$(test "$(out $D info -f '{{.ContainersPaused}}')" -ge 1 && echo yes || echo no)" yes
t life.exec-paused err $D exec "$C" true
t life.unpause ok $D unpause "$C"
c life.unpaused "$(out $D inspect -f '{{.State.Status}}' "$C")" running
t life.kill-signal ok $D kill -s HUP "$C"
t life.rename ok $D rename "$C" "$C-renamed"
c life.renamed "$(out $D inspect -f '{{.Name}}' "$C-renamed")" "/$C-renamed"
t life.update ok $D update --memory 128m --memory-swap 256m --cpus 0.5 --restart on-failure "$C-renamed"
c life.updated "$(out $D inspect -f '{{.HostConfig.Memory}} {{.HostConfig.NanoCpus}} {{.HostConfig.RestartPolicy.Name}}' "$C-renamed")" "134217728 500000000 on-failure"
c life.updated.cgroup "$(out $D exec "$C-renamed" cat /sys/fs/cgroup/memory.max)" 134217728
c life.top "$(raw $D top "$C-renamed" -o pid,comm | tail -1 | awk '{print $2}')" sleep
t life.top-default ok $D top "$C-renamed"
t life.stats ok $D stats --no-stream "$C-renamed"
c life.stats.format "$(out $D stats --no-stream --format '{{.Name}}' "$C-renamed")" "$C-renamed"
t life.diff.write ok $D exec "$C-renamed" sh -c 'mkdir -p /sweep && echo x > /sweep/new && rm -f /etc/motd'
c life.diff "$(raw $D diff "$C-renamed" | sort | tr '\n' ' ' | sed 's/ $//')" "A /sweep A /sweep/new C /etc D /etc/motd"
t life.commit "refuse:docker commit is not available" $D commit -c 'CMD ["cat","/sweep/new"]' -m sweep "$C-renamed" "$P-committed:1"
t life.export ok sh -c "$D export $C-renamed > $W/export.tar"
c life.export.has "$(tar -tf "$W/export.tar" 2>/dev/null | grep -c -E '^(\./)?sweep/new$')" 1
t life.kill ok $D kill "$C-renamed"
c life.wait "$(out $D wait "$C-renamed")" 137
t life.rm ok $D rm "$C-renamed"
t life.rm.missing err $D rm "$C-renamed"
c life.wait.code "$(out $D wait "$(out $D run -d $L "$I" sh -c 'exit 5')")" 5
c life.start-attach "$(out $D start -a "$(out $D create $L "$I" echo started)")" started
A=$($D run -d $L "$I" sh -c 'sleep 0.5; echo attached' 2>/dev/null)
c life.attach "$(out $D attach --no-stdin "$A")" attached
c life.rm-force "$($D rm -f "$(out $D run -d $L "$I" sleep 300)" >/dev/null 2>&1; echo $?)" 0
t life.rm-volumes ok sh -c "$D rm -v \$($D create -v /anon $L $I true)"
t life.container-prune ok $D container prune -f --filter "label=sweep=$P-none"

# ---- exec ------------------------------------------------------------------
E="$P-exec"
t exec.target ok $D run -d --name "$E" $L "$I" sleep 300
c exec.plain "$(out $D exec "$E" echo hi)" hi
c exec.stdin "$(echo in | $D exec -i "$E" cat 2>&1)" in
c exec.tty "$(out $D exec -t "$E" echo tty)" tty
c exec.user "$(out $D exec -u 1000 "$E" id -u)" 1000
c exec.workdir "$(out $D exec -w /tmp "$E" pwd)" /tmp
c exec.env "$(out $D exec -e X=1 "$E" sh -c 'echo $X')" 1
c exec.exit "$($D exec "$E" sh -c 'exit 4' >/dev/null 2>&1; echo $?)" 4
t exec.detach ok $D exec -d "$E" sleep 1
t exec.privileged refuse:privileged $D exec --privileged "$E" true

# ---- cp ----------------------------------------------------------------------
echo "into" >"$W/cp-in.txt"
t cp.in ok $D cp "$W/cp-in.txt" "$E:/tmp/cp-in.txt"
c cp.in.read "$(out $D exec "$E" cat /tmp/cp-in.txt)" into
t cp.out ok $D cp "$E:/etc/os-release" "$W/cp-out.txt"
c cp.out.read "$(test -s "$W/cp-out.txt" && echo copied)" copied
t cp.dir-out ok $D cp "$E:/etc/apk" "$W/apk"
t cp.archive.prep ok $D exec "$E" sh -c 'mkdir -p /own && echo o > /own/f && chown -R 1234:4321 /own'
t cp.archive-out ok $D cp -a "$E:/own" "$W/own"
t cp.archive-in ok $D cp -a "$W/cp-in.txt" "$E:/tmp/cp-a.txt"
t cp.stream-out ok sh -c "$D cp $E:/etc/os-release - | tar -t | grep -q os-release"
t cp.stream-in ok sh -c "tar -C $W -cf - cp-in.txt | $D cp - $E:/tmp/"
# The runtime's /etc files: read out as the container sees them, never written.
c cp.etc.out "$(out sh -c "$D cp $E:/etc/hostname - | tar -xO")" "$(out $D exec "$E" cat /etc/hostname)"
t cp.etc.in "refuse:managed by the runtime" $D cp "$W/cp-in.txt" "$E:/etc/hostname"
S="$P-stopped"
t cp.stopped.create ok $D create --name "$S" $L "$I" true
t cp.stopped-in ok $D cp "$W/cp-in.txt" "$S:/cp-in.txt"
t cp.stopped-out ok $D cp "$S:/cp-in.txt" "$W/cp-back.txt"
c cp.stopped.read "$(cat "$W/cp-back.txt" 2>/dev/null)" into

# ---- logs ------------------------------------------------------------------
G=$($D run -d $L "$I" sh -c 'for i in 1 2 3 4 5; do echo line$i; done; sleep 0.3; echo err >&2' 2>/dev/null)
$D wait "$G" >/dev/null 2>&1
c logs.all "$(out $D logs "$G")" "line1 line2 line3 line4 line5 err"
c logs.tail "$(out $D logs --tail 2 "$G")" "line5 err"
c logs.tail-stdout "$($D logs --tail 2 "$G" 2>/dev/null | tr '\n' ' ' | sed 's/ $//')" line5
c logs.since "$($D logs --since 1h "$G" 2>&1 | wc -l | tr -d ' ')" 6
c logs.since-future "$(raw $D logs --since "$(date -u -d @$(( $(date +%s) + 3600 )) +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -v+1H +%Y-%m-%dT%H:%M:%SZ)" "$G" 2>&1 | wc -l | tr -d ' ')" 0
c logs.until "$($D logs --until 2000-01-01T00:00:00Z "$G" 2>&1 | wc -l | tr -d ' ')" 0
sleep 2
c logs.until-now "$($D logs --until 1s "$G" 2>&1 | wc -l | tr -d ' ')" 6
c logs.timestamps "$(out $D logs -t --tail 1 "$G" | grep -c -E '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:]{8}\.[0-9]{9}Z err$')" 1
c logs.details "$(out $D logs --details --tail 1 "$G")" " err"
F=$($D run -d $L "$I" sh -c 'echo first; sleep 0.5; echo second' 2>/dev/null)
c logs.follow "$(out $D logs -f "$F")" "first second"
c logs.follow-tail "$(out $D logs -f --tail 1 "$($D run -d $L "$I" sh -c 'echo a; echo b; sleep 0.4; echo c' 2>/dev/null)")" "b c"

# ---- inspect and ps ----------------------------------------------------------
bg_t ps.all ok $D ps -a
bg_c_cmd ps.filter.status "$(printf '%s' "$G" | cut -c1-12)" sh -c "$D ps -aq --filter status=exited --filter id=$G | cut -c1-12"
bg_c_cmd ps.filter.exited "$(printf '%s' "$G" | cut -c1-12)" sh -c "$D ps -aq --filter exited=0 --filter id=$G | cut -c1-12"
bg_t ps.filter.volume ok $D ps -a --filter "volume=$P-vol0"
bg_t ps.filter.before ok $D ps -a --filter "before=$E"
bg_t ps.filter.since ok $D ps -a --filter "since=$G"
bg_t ps.filter.publish ok $D ps --filter publish=80
bg_t ps.filter.expose ok $D ps --filter expose=80
bg_t ps.filter.is-task ok $D ps --filter is-task=false
bg_t ps.last ok $D ps -n 2
bg_t ps.latest ok $D ps -l
bg_t ps.size ok $D ps -s
bg_t ps.format ok $D ps --format '{{.ID}} {{.Names}} {{.Status}} {{.Ports}} {{.Labels}} {{.Mounts}} {{.Networks}} {{.RunningFor}} {{.Size}}'
bg_t ps.format-json ok $D ps --format json
bg_t inspect.format ok $D inspect -f '{{.State.Status}} {{.State.StartedAt}} {{.HostConfig.RestartPolicy.Name}} {{json .Mounts}} {{json .NetworkSettings.Networks}} {{.Config.Image}} {{.Image}} {{.Path}} {{json .Args}} {{.State.Pid}} {{.LogPath}}' "$E"
bg_t inspect.size ok $D inspect -s "$E"
bg_c_cmd inspect.path sleep $D inspect -f '{{.Path}}' "$E"
bg_t inspect.type ok $D inspect --type container "$E"
bg_wait
c ps.filter.name "$(out $D ps -q --filter "name=^$E\$")" "$(out $D inspect -f '{{slice .Id 0 12}}' "$E")"
c ps.filter.ancestor "$(out $D ps -q --filter ancestor="$I" --filter "id=$($D inspect -f '{{.Id}}' "$E")")" "$(out $D inspect -f '{{slice .Id 0 12}}' "$E")"

# ---- networks ----------------------------------------------------------------
N="$P-net"
t net.create ok $D network create $L --subnet 172.31.$(( $$ % 200 + 20 )).0/24 --gateway 172.31.$(( $$ % 200 + 20 )).1 --attachable "$N"
SUB=172.31.$(( $$ % 200 + 20 ))
t net.create.internal ok $D network create $L --internal "$N-int"
c net.inspect "$(out $D network inspect -f '{{(index .IPAM.Config 0).Subnet}} {{(index .IPAM.Config 0).Gateway}} {{.Labels.sweep}}' "$N")" "$SUB.0/24 $SUB.1 $P"
c net.inspect.bridge-gateway "$(out $D network inspect bridge --format '{{(index .IPAM.Config 0).Gateway}}' | grep -c -E '^[0-9.]+$')" 1
t net.run-static-ip ok $D run -d --name "$P-n1" --network "$N" --ip "$SUB.10" --network-alias svc1 $L "$I" sleep 300
c net.static-ip "$(out $D inspect -f "{{(index .NetworkSettings.Networks \"$N\").IPAddress}}" "$P-n1")" "$SUB.10"
c net.alias-dns "$(out $D run --rm --network "$N" $L "$I" sh -c 'getent hosts svc1 | cut -d" " -f1')" "$SUB.10"
c net.name-dns "$(out $D run --rm --network "$N" $L "$I" sh -c "getent hosts $P-n1 | cut -d' ' -f1")" "$SUB.10"
t net.connect.target ok $D run -d --name "$P-n2" --network "$N-int" $L "$I" sleep 300
t net.connect.bridge-target ok $D run -d --name "$P-nb" $L "$I" sleep 300
t net.connect.default-bridge "refuse:a container on the default bridge network cannot join another network" $D network connect "$N" "$P-nb"
t net.connect ok $D network connect --alias svc2 --ip "$SUB.20" "$N" "$P-n2"
c net.connect.dns "$(out $D run --rm --network "$N" $L "$I" sh -c 'getent hosts svc2 | cut -d" " -f1')" "$SUB.20"
c net.inspect.aliases "$(out $D inspect -f "{{json (index .NetworkSettings.Networks \"$N\").Aliases}}" "$P-n2" | grep -c svc2)" 1
c net.inspect.containers "$(out $D network inspect -f '{{len .Containers}}' "$N")" 2
t net.disconnect ok $D network disconnect "$N" "$P-n2"
c net.ls.filter "$(raw $D network ls -q --filter "label=sweep=$P" | wc -l | tr -d ' ')" 2
t net.rm.in-use err $D network rm "$N"
t net.prune ok $D network prune -f --filter "label=sweep=$P-none"

# ---- volumes -----------------------------------------------------------------
V="$P-vol"
t vol.create ok $D volume create $L --label team=ci "$V"
c vol.inspect "$(out $D volume inspect -f '{{.Name}} {{.Driver}} {{.Labels.team}}' "$V")" "$V local ci"
c vol.ls.filter "$(out $D volume ls -q --filter label=team=ci --filter "label=sweep=$P")" "$V"
t vol.ls.dangling ok $D volume ls --filter dangling=true
t vol.create.opts note $D volume create $L --opt type=tmpfs --opt device=tmpfs "$V-tmpfs"
t vol.rm ok $D volume rm "$V"
t vol.create.prune ok $D volume create $L --label prune=me "$V-p"
t vol.prune ok $D volume prune -f --filter label=prune=me
c vol.prune.keeps-named "$($D volume inspect "$V-p" >/dev/null 2>&1; echo $?)" 0
t vol.prune.named ok $D volume prune -af --filter label=prune=me
c vol.pruned "$($D volume inspect "$V-p" >/dev/null 2>&1; echo $?)" 1
t vol.prune.all ok $D volume prune -af --filter "label=sweep=$P-none"

# ---- events --------------------------------------------------------------------
# Advance past the current integer second so events emitted during the fast vol.*
# block immediately above have TimeNano <= $ev_until (integer seconds have .000ns).
sleep 1
ev_until=$(date +%s)
t events.window ok $D events --since "$since" --until "$ev_until" --filter type=container --filter event=start
c events.has-rename "$(raw $D events --since "$since" --until "$ev_until" --filter event=rename --format '{{.Actor.Attributes.oldName}}' | grep -c "/$C")" 1
c events.network "$(raw $D events --since "$since" --until "$ev_until" --filter type=network --filter "network=$N" --format '{{.Action}}' | grep -c '^create$')" 1
c events.volume "$(raw $D events --since "$since" --until "$ev_until" --filter type=volume --filter "volume=$V" --format '{{.Action}}' | grep -c '^create$')" 1

# ---- compose -----------------------------------------------------------------
CP="$W/compose"
mkdir -p "$CP/ctx"
printf 'APP_MODE=env-file\n' >"$CP/app.env"
printf 's3cret\n' >"$CP/secret.txt"
printf 'FROM alpine:3.20\nRUN echo built > /built\n' >"$CP/ctx/Dockerfile"
cat >"$CP/compose.yaml" <<EOF
name: ${P}c
services:
  db:
    image: redis:7-alpine
    labels: [sweep=$P]
    healthcheck: {test: ["CMD", "redis-cli", "ping"], interval: 1s, timeout: 2s, retries: 10}
  migrate:
    image: alpine:3.20
    labels: [sweep=$P]
    command: ["sh", "-c", "echo migrated"]
  app:
    image: alpine:3.20
    labels: [sweep=$P]
    command: ["sh", "-c", "echo app-up; sleep 300"]
    env_file: [app.env]
    environment: {FROM_COMPOSE: "yes"}
    depends_on:
      db: {condition: service_healthy}
      migrate: {condition: service_completed_successfully}
    configs: [{source: inline, target: /etc/inline.conf}]
    secrets: [envsecret]
    healthcheck: {test: ["CMD", "true"], interval: 1s, retries: 3}
  built:
    build: ./ctx
    image: $P-compose-built:1
    labels: [sweep=$P]
    command: ["sleep", "300"]
  extra:
    image: alpine:3.20
    labels: [sweep=$P]
    profiles: [debug]
    command: ["sleep", "300"]
  waiter:
    image: alpine:3.20
    labels: [sweep=$P]
    profiles: [wait]
    command: ["sh", "-c", "sleep 1; exit 4"]
  options:
    image: alpine:3.20
    labels: [sweep=$P]
    command: ["sleep", "300"]
    restart: unless-stopped
    init: true
    shm_size: 96m
    hostname: opts
    extra_hosts: ["svc.example:10.9.8.7"]
    stop_grace_period: 3s
    stop_signal: SIGINT
    tmpfs: ["/scratch:size=4m"]
    volumes: ["/anon"]
    ulimits: {nofile: {soft: 4096, hard: 8192}}
    group_add: ["2345"]
configs:
  inline: {content: "inline-config"}
secrets:
  envsecret: {environment: SWEEP_SECRET}
  filesecret: {file: ./secret.txt}
EOF
cat >"$CP/compose.file-secret.yaml" <<EOF
services:
  app:
    secrets: [filesecret]
EOF
DC() { SWEEP_SECRET=from-env $D compose -p "${P}c" --project-directory "$CP" -f "$CP/compose.yaml" "$@"; }
t compose.config ok DC config -q
t compose.pull ok DC pull -q --ignore-buildable
t compose.build ok DC build -q
t compose.up ok DC up -d --wait --wait-timeout 120
c compose.ps "$(raw DC ps --services --status running | sort | tr '\n' ' ' | sed 's/ $//')" "app built db options"
c compose.options "$(out DC exec -T options sh -c 'cat /proc/1/comm; hostname; df -k /dev/shm | tail -1 | awk "{print \$2}"; grep -c svc.example /etc/hosts; test -d /anon && echo anon; ulimit -n; id -G | grep -c 2345')" "docker-init opts 98304 1 anon 4096 1"
c compose.options.inspect "$(out $D inspect -f '{{.HostConfig.RestartPolicy.Name}} {{.Config.StopSignal}} {{.Config.StopTimeout}}' "${P}c-options-1")" "unless-stopped SIGINT 3"
t compose.ps.json ok DC ps --format json -a
c compose.depends.completed "$(out DC ps -a --format '{{.Service}} {{.State}} {{.ExitCode}}' migrate)" "migrate exited 0"
c compose.health "$(out DC ps --format '{{.Health}}' db)" healthy
c compose.logs "$(out DC logs --no-color --no-log-prefix app)" app-up
c compose.logs.tail "$(out DC logs --no-color --no-log-prefix --tail=1 migrate)" migrated
t compose.logs.timestamps ok DC logs --no-color -t --since 1h app
c compose.exec "$(out DC exec -T app sh -c 'echo $APP_MODE $FROM_COMPOSE')" "env-file yes"
c compose.config.inline "$(out DC exec -T app cat /etc/inline.conf)" inline-config
c compose.secret.env "$(out DC exec -T app cat /run/secrets/envsecret)" from-env
# A --rm run of a service with configs or secrets: the engine now prepares
# AutoRemove rootfs on PUT /archive before start, matching dockerd.
c compose.run-rm-configs "$(DC run --rm -T --no-deps app echo ran 2>/dev/null)" ran
c compose.run "$(DC run -T --no-deps app echo ran 2>/dev/null)" ran
c compose.run-rm "$(DC run --rm -T --no-deps migrate 2>/dev/null)" migrated
c compose.cp.out "$(DC cp app:/etc/inline.conf - 2>/dev/null | tar -xO 2>/dev/null)" inline-config
t compose.cp.in ok DC cp "$CP/app.env" app:/tmp/app.env
t compose.top ok DC top app
t compose.port note DC port db 6379
t compose.wait.start ok DC --profile wait up -d waiter
c compose.wait "$(DC --profile wait wait waiter >/dev/null 2>&1; echo $?)" 4
# In the foreground compose 5 subscribes to the project's events from the
# daemon's clock (info.SystemTime) and exits with the service's code.
c compose.up.foreground "$(within 120 DC --profile wait up --no-color --abort-on-container-exit --exit-code-from waiter waiter >"$W/logs/compose.up.foreground.out" 2>&1; echo $?)" 4
c compose.up.foreground.exit "$(grep -c 'exited with code 4' "$W/logs/compose.up.foreground.out")" 1
t compose.restart ok DC restart -t 1 app
t compose.stop ok DC stop -t 1 built
t compose.start ok DC start built
t compose.recreate ok DC up -d --wait --force-recreate --no-deps app
c compose.recreated.name "$(out $D ps --filter "label=com.docker.compose.project=${P}c" --filter label=com.docker.compose.service=app --format '{{.Names}}')" "${P}c-app-1"
t compose.profile ok DC --profile debug up -d extra
c compose.profile.running "$(raw DC --profile debug ps --services --status running | grep -c '^extra$')" 1
t compose.secret.file note env SWEEP_SECRET=x $D compose -p "${P}c" --project-directory "$CP" -f "$CP/compose.yaml" -f "$CP/compose.file-secret.yaml" up -d --wait --no-deps app
t compose.down ok DC --profile debug --profile wait down -v --remove-orphans -t 1
c compose.down.gone "$(raw $D ps -aq --filter "label=com.docker.compose.project=${P}c" | wc -l | tr -d ' ')" 0

# ---- registry push -------------------------------------------------------------
t push.registry note $D run -d --name "$P-reg" -p 5000 $L registry:2
REG=$($D port "$P-reg" 5000/tcp 2>/dev/null | head -1)
t push.tag note $D tag "$I" "$REG/sweep/$P:1"
t push note $D push "$REG/sweep/$P:1"

# ---- system prune (scoped to what this sweep made, by label) --------------
t sys.prune ok $D system prune -f --filter "label=sweep=$P-none"
t sys.events.since ok $D system events --since "$since" --until "$(date +%s)"

pass=$(awk -F'\t' '$2 == "pass"' "$R" | wc -l | tr -d ' ')
refused=$(awk -F'\t' '$2 == "refused"' "$R" | wc -l | tr -d ' ')
noted=$(awk -F'\t' '$2 == "noted"' "$R" | wc -l | tr -d ' ')
say "summary: $pass pass, $FAILS fail, $refused refused by name, $noted noted (of $(wc -l <"$R" | tr -d ' '))"
[ "$FAILS" = 0 ]
