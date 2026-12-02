#!/bin/sh
# scripts/gates/nested/dind.sh PHASE NAME NETWORK — docker:dind as GitLab runs
# it for a job: a privileged sibling on the job's network, TLS on 2376 with
# the certificates the daemon makes in /certs, the job's docker CLI pointed
# at it with DOCKER_HOST=tcp://NAME:2376.
#
#   up      start it from the job's own socket, wait for its API
#   checks  through it: a run, a build, and a published port reached from
#           the job at NAME:PORT
#
# Runs in a job container. Rows "id<TAB>ok|fail|noted<TAB>message" go to
# stdout, the tools' output to stderr.
set -u
phase=$1
name=$2
net=$3
certs=/tmp/$name-client

row() { printf '%s\t%s\t%s\n' "$1" "$2" "$(printf '%s' "$3" | tr '\t\n' '  ')"; }
ms() { awk '{printf "%d\n", $1 * 1000}' /proc/uptime; }
secs() { awk -v a="$1" -v b="$2" 'BEGIN { printf "%.1f", (b - a) / 1000 }'; }
nested() { DOCKER_HOST="tcp://$name:2376" DOCKER_TLS_VERIFY=1 DOCKER_CERT_PATH="$certs" docker "$@"; }

up() {
    t0=$(ms)
    docker run -d --privileged --name "$name" --hostname "$name" --network "$net" -e DOCKER_TLS_CERTDIR=/certs docker:28-dind >&2 ||
        { row dind.start fail "docker run --privileged docker:28-dind refused or failed" && return 1; }
    i=0
    until docker logs "$name" 2>&1 | grep -q 'API listen on .*:2376'; do
        i=$((i + 1))
        if [ "$i" -gt 120 ] || [ "$(docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null)" != true ]; then
            row dind.start fail "the daemon never listened on 2376: $(docker logs --tail 8 "$name" 2>&1)"
            return 1
        fi
        sleep 1
    done
    rm -rf "$certs"
    docker cp "$name:/certs/client" "$certs" >&2 || { row dind.start fail "docker cp of /certs/client failed" && return 1; }
    t1=$(ms)
    v=$(nested version --format '{{.Server.Version}}' 2>&1)
    case $v in
    [0-9]*) row dind.start ok "docker:28-dind on $net answered at tcp://$name:2376 (TLS, certificates docker cp'd from /certs/client) $(secs "$t0" "$t1")s after its run: Docker $v" ;;
    *) row dind.start fail "tcp://$name:2376: $v" && return 1 ;;
    esac
    row dind.info noted "$(nested info --format 'storage {{.Driver}}, cgroup v{{.CgroupVersion}} {{.CgroupDriver}}, security {{.SecurityOptions}}' 2>&1)"
}

checks() {
    out=$(nested run --rm alpine:3.20 echo nested-run 2>&1)
    case $out in
    *nested-run) row dind.run ok "docker run through the nested daemon (it pulled alpine:3.20 itself)" ;;
    *) row dind.run fail "$out" ;;
    esac
    dir=$(mktemp -d)
    printf 'FROM alpine:3.20\nRUN echo nested-build >/b\n' >"$dir/Dockerfile"
    if nested build -q -t nested-build:1 "$dir" >&2 && [ "$(nested run --rm nested-build:1 cat /b 2>&1)" = nested-build ]; then
        row dind.build ok "docker build in the nested daemon, and its image run"
    else
        row dind.build fail "$(nested build -t nested-build:1 "$dir" 2>&1 | tail -3)"
    fi
    rm -rf "$dir"
    nested run -d --name nested-web -p 8080:80 nginx:alpine >&2
    out=""
    for _ in $(seq 1 30); do
        out=$(wget -qO- -T 3 "http://$name:8080/" 2>&1) && break
        sleep 1
    done
    case $out in
    *"Welcome to nginx"*) row dind.port ok "a port the nested daemon published (-p 8080:80) answered the job at $name:8080" ;;
    *) row dind.port fail "http://$name:8080/: $out; $(nested ps -a --format '{{.Names}} {{.Status}} {{.Ports}}' 2>&1 | tr '\n' ';')" ;;
    esac
}

case $phase in
up | checks) $phase ;;
*) echo "unknown phase $phase" >&2 && exit 2 ;;
esac
