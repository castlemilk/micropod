#!/usr/bin/env bash
# Package a versioned headless Linux node runner bundle for amd64 or arm64.
set -euo pipefail

arch="arm64"
out=""
version="0.23.3"

while [ $# -gt 0 ]; do
    case "$1" in
        --arch)
            arch="${2:-}"
            shift 2
            ;;
        --out)
            out="${2:-}"
            shift 2
            ;;
        --version)
            version="${2:-}"
            shift 2
            ;;
        *)
            echo "unknown option: $1" >&2
            exit 2
            ;;
    esac
done

case "$arch" in
    arm64|amd64) ;;
    *)
        echo "unsupported architecture: $arch (expected arm64 or amd64)" >&2
        exit 2
        ;;
esac

root=$(cd "$(dirname "$0")/.." && pwd)
if [ -z "$out" ]; then
    out="$root/.build/headless-node-$arch"
fi

mkdir -p "$out/bin" "$out/systemd"
commit=$(git -C "$root" rev-parse HEAD 2>/dev/null || echo "unknown")

(
    cd "$root/guest/runner"
    env -u GOROOT GOOS=linux GOARCH="$arch" CGO_ENABLED=0 \
        go build -trimpath -ldflags "-X main.engineCommit=$commit" -o "$out/bin/micropod-node-runner" .
)
chmod 0755 "$out/bin/micropod-node-runner"

runner_sha=$(shasum -a 256 "$out/bin/micropod-node-runner" | awk '{print $1}')

cat >"$out/systemd/micropod-node-runner.service" <<'EOF'
[Unit]
Description=Micropod Headless Linux Node Runner
After=network-online.target containerd.service
Wants=network-online.target

[Service]
Type=simple
ExecStart=/opt/micropod-node/bin/micropod-node-runner engine
Restart=always
RestartSec=2s
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
EOF

cat >"$out/node-bundle-manifest.json" <<EOF
{
  "schemaVersion": "micropod.headless-node-bundle/v1",
  "bundleVersion": "$version",
  "engineCommit": "$commit",
  "arch": "$arch",
  "platform": "linux/$arch",
  "apiVersion": "1.47",
  "artifacts": {
    "runner": {
      "path": "bin/micropod-node-runner",
      "sha256": "sha256:$runner_sha"
    },
    "containerd": {
      "version": "2.0.5",
      "required": true
    },
    "containerd-shim-runc-v2": {
      "version": "2.0.5",
      "required": true
    },
    "crun": {
      "version": "1.31",
      "required": true
    },
    "cni-plugins": {
      "version": "1.6.2",
      "required": true
    }
  },
  "supportedPodFeatures": [
    "multi-container-sandbox",
    "attempt-scoped-metrics",
    "startup-readiness-liveness-probes",
    "capacity-and-owner-drain",
    "identity-routed-streams",
    "emptydir-and-projected-volumes"
  ]
}
EOF
chmod 0644 "$out/node-bundle-manifest.json" "$out/systemd/micropod-node-runner.service"
echo "packaged headless Linux node runner bundle: $out (linux/$arch, sha256:$runner_sha)"
