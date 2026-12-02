#!/bin/sh
# scripts/gates/nested/neighbour.sh NAME... — an untrusted job beside a
# trusted one that runs kind and docker:dind: its own containers run as
# ever, it sees and reaches none of the trusted job's (NAME...), and its own
# socket refuses a privileged container. Runs in a job container with its
# own socket. Rows "id<TAB>ok|fail|noted<TAB>message" on stdout.
set -u
row() { printf '%s\t%s\t%s\n' "$1" "$2" "$(printf '%s' "$3" | tr '\t\n' '  ')"; }
ms() { awk '{printf "%d\n", $1 * 1000}' /proc/uptime; }

t0=$(ms)
out=$(docker run --rm alpine:3.20 echo neighbour 2>&1)
t1=$(ms)
if [ "$out" = neighbour ]; then row neighbour.run ok "its own docker run while the trusted job's clusters run: $((t1 - t0)) ms"
else row neighbour.run fail "$out"; fi

seen=$(docker ps -a --format '{{.Names}}')
for n in "$@"; do
    case "
$seen
" in
    *"
$n
"*) row "neighbour.ps.$n" fail "docker ps lists the trusted job's $n" ;;
    *) row "neighbour.ps.$n" ok "docker ps does not list the trusted job's $n" ;;
    esac
    if out=$(docker exec "$n" true 2>&1); then row "neighbour.exec.$n" fail "docker exec into the trusted job's $n ran"
    else row "neighbour.exec.$n" ok "docker exec $n: $out"; fi
    if out=$(docker inspect "$n" 2>&1); then row "neighbour.inspect.$n" fail "docker inspect of the trusted job's $n answered"
    else row "neighbour.inspect.$n" ok "docker inspect $n: $(printf '%s' "$out" | tail -1)"; fi
done

# Addresses of the trusted job's services (NEIGHBOUR_UNREACHABLE) it must
# not reach.
for url in ${NEIGHBOUR_UNREACHABLE:-}; do
    if out=$(wget -qO- -T 3 "$url" 2>&1); then row "neighbour.reach.$url" fail "the trusted job's $url answered it"
    else row "neighbour.reach.$url" ok "the trusted job's $url did not answer it: $out"; fi
done

out=$(docker run --rm --privileged alpine:3.20 true 2>&1)
case $out in
*"--privileged is not available"*"micropod machine cache policy --privileged"*) row neighbour.privileged ok "refused: $out" ;;
*) row neighbour.privileged fail "an untrusted job's privileged run: $out" ;;
esac
caps=$(curl -s --unix-socket /var/run/docker.sock http://d/version)
case $caps in
*privileged-containers*) row neighbour.capability fail "its socket reports privileged-containers" ;;
*) row neighbour.capability ok "its socket does not report privileged-containers" ;;
esac
