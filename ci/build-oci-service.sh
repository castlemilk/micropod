#!/bin/bash
# Native transport client, guest service, executor and the pinned standalone OCI runtime.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
client_only=false
if [[ ${1:-} == --client-only ]]; then client_only=true; shift; fi
out="${1:-$root/.build/oci-tools}"
manifest="$root/guest/oci-service/Cargo.toml"
export CARGO_TARGET_DIR="${CARGO_TARGET_DIR:-$root/.build/oci-cargo}"
if "$client_only"; then
    mkdir -p "$out"
    out="$(cd "$out" && pwd -P)"
    cargo build --locked --manifest-path "$manifest" --release
    install -m 0755 "$CARGO_TARGET_DIR/release/micropod-oci" "$out/client"
    exit 0
fi
mkdir -p "$out/guest"
out="$(cd "$out" && pwd -P)"
bash "$root/ci/fetch-crun.sh" "$out/guest/crun-1.31-arm64"
chmod 0755 "$out/guest/crun-1.31-arm64"
export CARGO_TARGET_AARCH64_UNKNOWN_LINUX_MUSL_LINKER=rust-lld
cargo build --locked --manifest-path "$manifest" --release
cargo build --locked --manifest-path "$manifest" --release --target aarch64-unknown-linux-musl
install -m 0755 "$CARGO_TARGET_DIR/release/micropod-oci" "$out/client"
install -m 0755 "$CARGO_TARGET_DIR/aarch64-unknown-linux-musl/release/micropod-oci" "$out/guest/service"
(cd "$root/guest" && env -u GOROOT GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -o "$out/guest/executor" ./cmd/oci-batch)
