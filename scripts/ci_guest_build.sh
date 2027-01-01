#!/usr/bin/env bash
# Build the Linux ARM64 sandbox inputs from the checkout root on the Mac rig.
set -euo pipefail

out="$RUNNER_TEMP/guest-tests"
mkdir -p "$out"
export GOOS=linux GOARCH=arm64 CGO_ENABLED=0

(cd vmm/guest-init && go vet ./... && go test -c -o "$out/guest-init.test" .) &
pid_init=$!
(cd guest && go vet ./... && go build -o /dev/null .) &
pid_guest=$!
# Compile the three test binaries in one Go invocation. The directory output
# keeps runner.test, dontcache.test and porttrace.test separate for the VM.
(cd guest/runner && go vet ./... && go test -c -o "$out/" . ./cmd/dontcache ./cmd/porttrace) &
pid_runner=$!

# Bash's multi-argument wait returns only the final child's status.
# Reap every module even if an earlier one failed.
status=0
for pid in "$pid_init" "$pid_guest" "$pid_runner"; do
    wait "$pid" || status=$?
done
exit "$status"
