#!/bin/sh
# scripts/bench_kind_engines/neighbour.sh NODE NAME... — scenario F of
# scripts/bench_kind_engines.sh: a second, ordinary job container with the
# engine's socket bound the same way, beside a first job whose kind cluster
# runs. Reports, as key=value lines: which of the first job's containers
# (NAME..., the job itself and its kind node) `docker ps -a` lists here,
# whether a --privileged container runs from here, and what
# `docker rm -f NODE` (the first job's kind node: run it only on a
# sacrificial cluster) does.
set -u
node=$1
shift
one() { printf '%s' "$1" | tr '\n\t' '  ' | cut -c1-400; }
all=$(docker ps -a --format '{{.Names}}' 2>&1)
echo "ps_total=$(printf '%s\n' "$all" | grep -c .)"
seen=0
for n in "$@"; do
    if printf '%s\n' "$all" | grep -qx "$n"; then seen=$((seen + 1)) && echo "ps_sees=$n"; else echo "ps_hides=$n"; fi
done
echo "ps_seen_of_first_job=$seen/$#"
out=$(docker run --rm --privileged alpine:3.20 sh -c 'grep CapEff /proc/self/status' 2>&1)
echo "privileged_rc=$?"
echo "privileged_out=$(one "$out")"
out=$(docker rm -f "$node" 2>&1)
echo "rm_rc=$?"
echo "rm_out=$(one "$out")"
