#!/usr/bin/env bash
# Runs the built Swift tests (after `swift build --build-tests`) as three
# concurrent `swift test --skip-build` groups on one runner. Each group runs
# its tests serially in one process, as a single `swift test` did; only the
# groups overlap. Group 3 runs every test that groups 1 and 2 do not select,
# so the groups cover the suite exactly and a new test target lands in
# group 3.
#
# SwiftPM holds .build's build database while it runs, so two `swift test`
# processes cannot share a scratch path. Groups 2 and 3 run from APFS clones
# of .build (cp -c), which cost seconds and no space until written.
#
#   bash scripts/ci_swift_test.sh [extra swift test arguments...]
set -euo pipefail

GROUP_1="${GROUP_1:-MicropodAppTests|MicropodIntegrationTests}"
GROUP_2="${GROUP_2:-MicropodRuntimeTests|MicropodAPITests}"
work="${RUNNER_TEMP:-${TMPDIR:-/tmp}}/swift-test"
rm -rf "$work"
mkdir -p "$work"
for n in 2 3; do
    cp -cR .build "$work/build-$n"
done

group() {
    local n=$1
    shift
    swift test --skip-build "$@" >"$work/group-$n.log" 2>&1
}

pids=()
group 1 --filter "^(${GROUP_1})\\." "$@" &
pids+=("$!")
group 2 --scratch-path "$work/build-2" --filter "^(${GROUP_2})\\." "$@" &
pids+=("$!")
group 3 --scratch-path "$work/build-3" --skip "^(${GROUP_1}|${GROUP_2})\\." "$@" &
pids+=("$!")

status=0
for n in 1 2 3; do
    if wait "${pids[$((n - 1))]}"; then result=passed; else result=failed; status=1; fi
    echo "::group::Swift test group $n ($result)"
    cat "$work/group-$n.log"
    echo "::endgroup::"
    [ "$result" = passed ] || echo "::error::Swift test group $n failed; its log is in the group above"
done
for n in 1 2 3; do
    grep -h -E 'Executed [0-9]+ tests?, with|Test run with [0-9]+ tests' "$work/group-$n.log" | tail -2 | sed "s/^/group $n: /"
done
rm -rf "$work/build-2" "$work/build-3"
exit "$status"
