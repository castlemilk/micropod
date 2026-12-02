#!/bin/sh
# scripts/gates/nested/kind.sh PHASE CLUSTER [NODES] — kind through a Docker
# socket, in phases the gate times and looks at the machine between:
#
#   create  kind create cluster (NODES nodes, one by default), then every node
#           Ready; the times go to $KIND_DIR/timing
#   checks  a pod Running (its image pulled by the node), Service DNS from
#           another pod (on another node when there are two), the API server
#           from here, and, with KIND_LOAD_IMAGE, that image kind-loaded and
#           run with imagePullPolicy Never (it prints KIND_LOAD_STAMP)
#   delete  kind delete cluster, and nothing of it left: no container, no
#           volume it made
#
# Runs on the Mac against the machine's socket (DOCKER_HOST) and in a job
# container against its own socket. Needs docker, kind and kubectl. Rows
# "id<TAB>ok|fail|noted<TAB>message" go to stdout, the tools' output to
# stderr. KIND_DIR (/tmp/kind-CLUSTER) holds the kubeconfig;
# KIND_API_PORT pins the API server's port on this side.
set -u
phase=$1
name=$2
nodes=${3:-1}
dir=${KIND_DIR:-/tmp/kind-$name}
mkdir -p "$dir"
export KUBECONFIG="$dir/kubeconfig"

row() { printf '%s\t%s\t%s\n' "$1" "$2" "$(printf '%s' "$3" | tr '\t\n' '  ')"; }
ms() {
    if [ -r /proc/uptime ]; then awk '{printf "%d\n", $1 * 1000}' /proc/uptime
    else python3 -c 'import time; print(int(time.time() * 1000))'; fi
}
secs() { awk -v a="$1" -v b="$2" 'BEGIN { printf "%.1f", (b - a) / 1000 }'; }
# until POD SECONDS: wait for a pod that runs once to finish.
until_done() {
    i=0
    while [ "$i" -lt "$2" ]; do
        case $(kubectl get pod "$1" -o jsonpath='{.status.phase}' 2>/dev/null) in Succeeded | Failed) return 0 ;; esac
        sleep 2
        i=$((i + 2))
    done
    return 1
}
node_of() { kubectl get pod "$1" -o jsonpath='{.spec.nodeName}' 2>/dev/null; }

create() {
    cfg="$dir/config.yaml"
    {
        echo "kind: Cluster"
        echo "apiVersion: kind.x-k8s.io/v1alpha4"
        if [ -n "${KIND_API_PORT:-}" ]; then
            echo "networking:"
            echo "  apiServerAddress: 127.0.0.1"
            echo "  apiServerPort: $KIND_API_PORT"
        fi
        echo "nodes:"
        echo "- role: control-plane"
        i=1
        while [ "$i" -lt "$nodes" ]; do echo "- role: worker" && i=$((i + 1)); done
    } >"$cfg"
    docker volume ls -q | sort >"$dir/volumes-before"
    t0=$(ms)
    kind create cluster --name "$name" --config "$cfg" --kubeconfig "$KUBECONFIG" --retain >&2
    rc=$?
    t1=$(ms)
    if [ "$rc" != 0 ]; then
        row "kind.$name.create" fail "kind create cluster exit $rc after $(secs "$t0" "$t1")s: $(docker ps -a --filter "label=io.x-k8s.kind.cluster=$name" --format '{{.Names}} {{.Status}}' | tr '\n' ';')"
        for n in $(docker ps -aq --filter "label=io.x-k8s.kind.cluster=$name"); do
            echo "---- docker logs --tail 80 $n" >&2
            docker logs --tail 80 "$n" >&2 2>&1
        done
        return 1
    fi
    if kubectl wait --for=condition=Ready nodes --all --timeout=300s >&2; then
        t2=$(ms)
        row "kind.$name.create" ok "$nodes node(s): kind create cluster took $(secs "$t0" "$t1")s; every node Ready $(secs "$t0" "$t2")s after it began"
        printf '%s\t%s\t%s\t%s\n' "$name" "$nodes" "$(secs "$t0" "$t1")" "$(secs "$t0" "$t2")" >"$dir/timing"
    else
        row "kind.$name.ready" fail "nodes not Ready in 300s: $(kubectl get nodes --no-headers 2>&1 | tr '\n' ';')"
        return 1
    fi
}

checks() {
    # The API server from here: kind's kubeconfig names this side's address.
    server=$(kubectl config view -o jsonpath='{.clusters[0].cluster.server}')
    version=$(kubectl get --raw /version 2>&1 | sed -n 's/.*"gitVersion": *"\([^"]*\)".*/\1/p')
    if [ -n "$version" ]; then row "kind.$name.kubectl" ok "kubectl here reached the API server $version at $server"
    else row "kind.$name.kubectl" fail "kubectl get --raw /version at $server: $(kubectl get --raw /version 2>&1 | tail -1)"; fi

    # A pod whose image the node pulls itself.
    kubectl run web --image=nginx:alpine --port 80 >&2
    if kubectl wait --for=condition=Ready pod/web --timeout=300s >&2; then
        row "kind.$name.pod" ok "nginx:alpine pulled by the node and Running on $(node_of web)"
    else
        row "kind.$name.pod" fail "web: $(kubectl get pod web --no-headers 2>&1); $(kubectl describe pod web 2>&1 | tail -6)"
    fi

    # Service DNS from another pod, on the other node when there are two.
    kubectl expose pod web --port 80 >&2
    overrides=""
    if [ "$nodes" -gt 1 ]; then
        other=$(kubectl get nodes -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' | grep -vx "$(node_of web)" | head -1)
        [ -n "$other" ] && overrides="{\"spec\":{\"nodeName\":\"$other\"}}"
    fi
    kubectl run probe --image=busybox:1.36 --restart=Never ${overrides:+--overrides="$overrides"} --command -- \
        sh -c 'for i in 1 2 3 4 5 6 7 8 9 10; do wget -qO- -T 5 http://web.default.svc.cluster.local/ && exit 0; sleep 3; done; exit 1' >&2
    until_done probe 300
    out=$(kubectl logs probe 2>&1)
    case $out in
    *"Welcome to nginx"*) row "kind.$name.service-dns" ok "a pod on $(node_of probe) fetched http://web.default.svc.cluster.local/ (web on $(node_of web))" ;;
    *) row "kind.$name.service-dns" fail "probe $(kubectl get pod probe --no-headers 2>&1): $(printf '%s' "$out" | tail -3)" ;;
    esac

    # An image from this side's engine, kind-loaded, never pulled.
    if [ -n "${KIND_LOAD_IMAGE:-}" ]; then
        t0=$(ms)
        if kind load docker-image "$KIND_LOAD_IMAGE" --name "$name" >&2; then
            t1=$(ms)
            kubectl run loaded --image="$KIND_LOAD_IMAGE" --image-pull-policy=Never --restart=Never --command -- cat /stamp >&2
            until_done loaded 120
            out=$(kubectl logs loaded 2>&1)
            if [ "$out" = "${KIND_LOAD_STAMP:-}" ]; then
                row "kind.$name.load" ok "kind load docker-image $KIND_LOAD_IMAGE ($(secs "$t0" "$t1")s), then a pod with imagePullPolicy Never printed its stamp"
            else
                row "kind.$name.load" fail "the loaded image's pod: $(kubectl get pod loaded --no-headers 2>&1): $out"
            fi
        else
            row "kind.$name.load" fail "kind load docker-image $KIND_LOAD_IMAGE failed"
        fi
    fi
}

delete() {
    kind delete cluster --name "$name" --kubeconfig "$KUBECONFIG" >&2
    rc=$?
    left=$(docker ps -aq --filter "label=io.x-k8s.kind.cluster=$name" | tr '\n' ' ')
    docker volume ls -q | sort >"$dir/volumes-after"
    volumes=$(comm -13 "$dir/volumes-before" "$dir/volumes-after" | tr '\n' ' ')
    if [ "$rc" = 0 ] && [ -z "$left" ] && [ -z "$volumes" ]; then
        row "kind.$name.delete" ok "kind delete cluster left no container and no volume"
    else
        row "kind.$name.delete" fail "exit $rc; containers left: ${left:-none}; volumes left: ${volumes:-none}"
    fi
}

case $phase in
create | checks | delete) $phase ;;
*) echo "unknown phase $phase" >&2 && exit 2 ;;
esac
