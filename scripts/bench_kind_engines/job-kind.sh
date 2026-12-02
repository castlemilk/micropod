#!/bin/sh
# scripts/bench_kind_engines/job-kind.sh PHASE CLUSTER [MODE NODE-IMAGE POD-IMAGE]
# — kind in a CI job container that holds the engine's socket at
# /var/run/docker.sock, timed from inside the job (scenario E of
# scripts/bench_kind_engines.sh).
#
#   create  kind create cluster (one node); then, with MODE internal, the
#           extra steps a job needs where the API server is published on the
#           engine's loopback, not the job's: `docker network connect kind`
#           this job and `kind export kubeconfig --internal`; then the node
#           Ready from here, then a pod of POD-IMAGE (already in the node,
#           imagePullPolicy Never) Running. MODE loopback (Micropod's trusted
#           job) uses kind's kubeconfig as written.
#   delete  kind delete cluster
#
# Prints one line of key=value timings (milliseconds) on stdout; the tools'
# output goes to stderr.
set -u
phase=$1
name=$2
mode=${3:-loopback}
node_image=${4:-}
pod_image=${5:-}
dir=/tmp/kb-$name
mkdir -p "$dir"
export KUBECONFIG="$dir/kubeconfig"
ms() { awk '{printf "%d\n", $1 * 1000}' /proc/uptime; }

case $phase in
create)
    t0=$(ms)
    kind create cluster --name "$name" --image "$node_image" --kubeconfig "$KUBECONFIG" >&2 || { echo "error=kind-create-exit-$? create_ms=$(($(ms) - t0))"; exit 1; }
    t1=$(ms)
    if [ "$mode" = internal ]; then
        docker network connect kind "$(hostname)" >&2 || { echo "error=network-connect"; exit 1; }
        kind export kubeconfig --name "$name" --internal --kubeconfig "$KUBECONFIG" >&2 || { echo "error=export-internal"; exit 1; }
    fi
    t2=$(ms)
    server=$(kubectl config view -o jsonpath='{.clusters[0].cluster.server}')
    i=0
    until [ "$(kubectl get nodes -o jsonpath='{range .items[*]}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' 2>/dev/null)" = True ]; do
        i=$((i + 1))
        [ "$i" -gt 1200 ] && { echo "error=not-ready-in-300s server=$server last=$(kubectl get nodes --no-headers 2>&1 | tail -1 | tr ' ' '_')"; exit 1; }
        sleep 0.25
    done
    t3=$(ms)
    kubectl run kbpod --image="$pod_image" --image-pull-policy=Never --restart=Never >&2 || { echo "error=kubectl-run"; exit 1; }
    i=0
    until [ "$(kubectl get pod kbpod -o jsonpath='{.status.phase}' 2>/dev/null)" = Running ]; do
        i=$((i + 1))
        [ "$i" -gt 1200 ] && { echo "error=pod-not-running-in-300s"; exit 1; }
        sleep 0.25
    done
    t4=$(ms)
    echo "create_ms=$((t1 - t0)) workaround_ms=$((t2 - t1)) ready_ms=$((t3 - t0)) pod_ms=$((t4 - t3)) total_ms=$((t4 - t0)) server=$server"
    ;;
delete)
    t0=$(ms)
    kind delete cluster --name "$name" --kubeconfig "$KUBECONFIG" >&2
    rc=$?
    echo "delete_ms=$(($(ms) - t0)) delete_rc=$rc"
    ;;
*) echo "unknown phase $phase" >&2 && exit 2 ;;
esac
