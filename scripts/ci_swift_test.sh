#!/usr/bin/env bash
# Runs the built Swift tests (swift build --build-tests first) as three
# concurrent `swift test --skip-build` processes on one runner. Each group
# runs its tests serially in one process, as a single `swift test` did; the
# groups only overlap each other. Group 3 runs every test that groups 1 and 2
# do not select, so the groups cover the suite exactly and a new test target
# lands in group 3.
#
# `swift test --parallel` was measured instead: it runs every test in its own
# process, about 0.2 s each for 2716 tests, so on three cores it saved a
# quarter of the serial time where three groups save two thirds.
#
#   bash scripts/ci_swift_test.sh [extra swift test arguments...]
set -euo pipefail

GROUP_1="${GROUP_1:-MicropodAppTests|MicropodIntegrationTests}"
GROUP_2="${GROUP_2:-MicropodRuntimeTests|MicropodAPITests}"
logs="${RUNNER_TEMP:-${TMPDIR:-/tmp}}/swift-test"
mkdir -p "$logs"

# SwiftPM locks .build for the whole command; the groups only read the built
# products, so they ignore the lock.
group() {
    local n=$1
    shift
    swift test --skip-build --ignore-lock "$@" >"$logs/group-$n.log" 2>&1
}

pids=()
group 1 --filter "^(${GROUP_1})\\." "$@" &
pids+=("$!")
group 2 --filter "^(${GROUP_2})\\." "$@" &
pids+=("$!")
group 3 --skip "^(${GROUP_1}|${GROUP_2})\\." "$@" &
pids+=("$!")

status=0
for n in 1 2 3; do
    if wait "${pids[$((n - 1))]}"; then result=passed; else result=failed; status=1; fi
    echo "::group::Swift test group $n ($result)"
    cat "$logs/group-$n.log"
    echo "::endgroup::"
    [ "$result" = passed ] || echo "::error::Swift test group $n failed; its log is in the group above"
done
for n in 1 2 3; do
    grep -h -E 'Executed [0-9]+ tests?, with|Test run with [0-9]+ tests' "$logs/group-$n.log" | tail -2 | sed "s/^/group $n: /"
done
exit "$status"
