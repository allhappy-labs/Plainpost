#!/usr/bin/env bash
set -euo pipefail

# Runs the wall-clock budget tests with their budgets on (PLAINPOST_PERF_BUDGETS=1). Ordinary runs skip those
# assertions: another process's load failed them on a shared machine (InboxSplitStoreTests' 1 s budget at 0.96 to
# 1.5 s, load 9 to 45). What they guard is held in every run another way (for split counts, the Go twin's query-plan
# check: every lookup by an index, no scan). Run this on a quiet machine; it prints the load average first.
#
#   Scripts/test-perf-budgets.sh               build the core and the tests, then run every budget test
#   Scripts/test-perf-budgets.sh --skip-build  run against the current build
#   Scripts/test-perf-budgets.sh --go-only     only the Go budget tests (Linux too): no Swift build or tests
#
# The Go part includes phase 7's G5 (TestCalendarCallTiming, core/ffi): the calendar calls through the ABI against
# their absolute limits, about two minutes with its seeding; PLAINPOST_CALENDAR_CALL_TIMING_ROUNDS sets its runs.
#
# iOS: pass the variable to the test runner, e.g.
#   TEST_RUNNER_PLAINPOST_PERF_BUDGETS=1 xcodebuild test ... -only-testing:PlainpostDBTests/InboxSplitStoreTests/testSplitCountsStayFastOnALargeInbox

cd "$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)/.."

swift_budget_tests=(
    "InboxSplitStoreTests/testSplitCountsStayFastOnALargeInbox"
)
go_budget_tests='^TestSplitCountsStayFastOnALargeInbox$'
go_budget_packages=(./core/store/sqlite)

mode="${1:-}"
if [[ "$mode" != "--skip-build" && "$mode" != "--go-only" ]]; then
    Scripts/build-core.sh
    swift build --build-tests
fi

echo "load average: $(sysctl -n vm.loadavg 2>/dev/null || cut -d' ' -f1-3 /proc/loadavg)"
status=0
if [[ "$mode" != "--go-only" ]]; then
    for test in "${swift_budget_tests[@]}"; do
        PLAINPOST_PERF_BUDGETS=1 swift test --skip-build --filter "$test" || status=1
    done
fi
(cd Services/PlainpostGo && go test -count=1 -tags "libsqlite3 sqlite_omit_load_extension" \
    -run "$go_budget_tests" "${go_budget_packages[@]}") || status=1
# G5: printed per workload as CALENDAR_CALL_TIMING lines.
(cd Services/PlainpostGo && PLAINPOST_CALENDAR_CALL_TIMING=1 go test -count=1 -timeout 20m -v \
    -tags "libsqlite3 sqlite_omit_load_extension" -run '^TestCalendarCallTiming$' ./core/ffi/ |
    grep -E 'CALENDAR_CALL_TIMING|^(--- |ok|FAIL|PASS)|_test\.go') || status=1
exit "$status"
