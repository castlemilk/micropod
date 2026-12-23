#!/bin/bash
# The real app, apart from the installed one: its own home, machine root,
# sockets and command line stand-in, no helpers, no updates. Ends its own PID.
set -uo pipefail
bin="$PWD/.build/debug/MicropodApp"; t=$(mktemp -d /private/tmp/mprun.XXXXXX); trap 'rm -rf "$t"' EXIT
before=$(pgrep -x Micropod | sort | tr '\n' ' ')
cat > "$t/windows.swift" <<'S'
import CoreGraphics
import Foundation
let pid = Int(CommandLine.arguments[1])!
for w in (CGWindowListCopyWindowInfo([.optionAll], kCGNullWindowID) as? [[String: Any]] ?? [])
where w[kCGWindowOwnerPID as String] as? Int == pid {
    print("window layer", w[kCGWindowLayer as String] ?? "", "onscreen", w[kCGWindowIsOnscreen as String] ?? 0, w[kCGWindowBounds as String] ?? "")
}
S
swiftc -o "$t/windows" "$t/windows.swift"
env -i PATH=/usr/bin:/bin USER="$USER" HOME="$t" CFFIXED_USER_HOME="$t" TMPDIR="$t/" \
  MICROPOD_AGENTS_DISABLED=1 MICROPOD_HVF_ROOT="$t/hvf" MICROPOD_CONTAINER_CLI_PATH=/usr/bin/false \
  MICROPOD_APP_CONTROL_SOCKET="$t/c.sock" MICROPOD_AGENT_RUN_DIR="$t/run" MICROPOD_SHIM_SOCKET="$t/d.sock" \
  MICROPOD_SHAREDFS_SOCKET="$t/s.sock" MICROPOD_API_SOCK="$t/a.sock" MICROPOD_API_PORT=1 \
  "$bin" -cli.manageLinks NO -SUEnableAutomaticChecks NO -onboardingComplete YES > "$t/log" 2>&1 &
pid=$!
for i in 1 2 3 4 5 6 7 8; do sleep 1; kill -0 $pid 2>/dev/null || { echo "EXITED after $i s"; wait $pid; echo "code $?"; tail -20 "$t/log"; exit 1; }; done
echo "ALIVE after 8 s"; "$t/windows" $pid
kill $pid; wait $pid; echo "ended, code $?"
tail -8 "$t/log"
after=$(pgrep -x Micropod | sort | tr '\n' ' ')
[ "$before" = "$after" ] && echo "installed Micropod untouched (same processes)" || echo "installed Micropod processes changed: '$before' '$after'"
