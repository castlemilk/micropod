#!/bin/sh
set -eu

# Copy this script and the Linux AMD64 Micropod binary (as runner) to a
# directory on the VM's persistent disk. Run bootstrap.sh /absolute/dir
# as root in a dedicated Agent37 Ubuntu VM.
data=${1:?Usage: bootstrap.sh /absolute/persistent/directory}
mode=${2:-prepare}
case "$data" in
    *[!A-Za-z0-9_./-]*) echo "Micropod data path contains unsupported characters" >&2; exit 2 ;;
    /*) ;;
    *) echo "Micropod requires an absolute data directory" >&2; exit 2 ;;
esac
test "$(id -u)" = 0
if [ "$mode" = engine ]; then
    # Keep the containerd socket and state private to the runner and its
    # shims. The Docker-compatible socket stays visible to Paprika.
    mount -t tmpfs -o mode=0755 tmpfs /run/containerd
    mount --bind "$data/store" /var/lib/containerd
    containerd --config "$data/containerd.toml" >"$data/containerd.log" 2>&1 &
    containerd_pid=$!
    trap 'kill "$containerd_pid" 2>/dev/null || true' EXIT
    "$data/runner" engine
    exit
fi

test "$(uname -m)" = x86_64
test -f "$data/runner"
# The engine bind-mounts its launcher binary into non-root workloads.
chmod 0755 "$data/runner"
test "$(findmnt -n -o FSTYPE -T "$data")" != overlay

# Serialize the setup of the machine's one Micropod socket.
exec 9>/run/micropod-bootstrap.lock
flock 9
if test -S /var/lib/micropod/docker.sock &&
   test "$(DOCKER_HOST=unix:///var/lib/micropod/docker.sock docker version --format '{{.Server.Platform.Name}}/{{.Server.Arch}}' 2>/dev/null)" = 'Micropod/amd64'; then
    exit 0
fi

export DEBIAN_FRONTEND=noninteractive
if ! command -v crun >/dev/null || ! test -x /usr/lib/cni/bridge; then
    apt-get update -qq
    apt-get install -y -qq --no-install-recommends crun containernetworking-plugins
fi
command -v containerd
command -v ctr
command -v docker
command -v iptables
install -d -m 0700 "$data/store" "$data/engine" "$data/cni" "$data/cni-state"
install -d -m 0755 /run/containerd /var/lib/containerd /opt/micropod-oci/runner/bin
if ! test -e /opt/micropod-oci/runner/bin/ctr; then
    ln -s "$(command -v ctr)" /opt/micropod-oci/runner/bin/ctr
fi
if ! test -e /var/lib/micropod; then
    ln -s "$data/engine" /var/lib/micropod
fi
test "$(readlink -f /var/lib/micropod)" = "$data/engine"

cat >"$data/containerd.toml" <<TOML
version = 3
root = "/var/lib/containerd"
state = "/run/containerd"
[grpc]
  address = "/run/containerd/containerd.sock"
[plugins."io.containerd.cri.v1.images".pinned_images]
  sandbox = "registry.k8s.io/pause:3.10"
[plugins."io.containerd.cri.v1.runtime".containerd]
  default_runtime_name = "crun"
[plugins."io.containerd.cri.v1.runtime".containerd.runtimes.crun]
  runtime_type = "io.containerd.runc.v2"
[plugins."io.containerd.cri.v1.runtime".containerd.runtimes.crun.options]
  BinaryName = "$(command -v crun)"
[plugins."io.containerd.cri.v1.runtime".cni]
  bin_dirs = ["/usr/lib/cni"]
  conf_dir = "$data/cni"
TOML
cat >"$data/cni/10-micropod.conflist" <<JSON
{"cniVersion":"1.0.0","name":"micropod-ci","plugins":[{"type":"bridge","bridge":"mpci0","isGateway":true,"ipMasq":true,"ipam":{"type":"host-local","dataDir":"$data/cni-state","ranges":[[{"subnet":"10.88.0.0/16"}]],"routes":[{"dst":"0.0.0.0/0"}]}}]}
JSON
nohup unshare --mount --propagation private "$data/bootstrap.sh" "$data" engine </dev/null >"$data/runner.log" 2>&1 9>&- &
engine_pid=$!
for _ in $(seq 1 40); do
    if test -S /var/lib/micropod/docker.sock; then
        test "$(DOCKER_HOST=unix:///var/lib/micropod/docker.sock docker version --format '{{.Server.Platform.Name}}/{{.Server.Arch}}')" = 'Micropod/amd64'
        exit
    fi
    kill -0 "$engine_pid" 2>/dev/null || break
    sleep 1
done
tail -n 12 "$data/containerd.log" "$data/runner.log" >&2
exit 1
