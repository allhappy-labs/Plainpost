#!/usr/bin/env bash
set -euo pipefail

# Gives this test invocation a TMPDIR of its own and removes it only after the SwiftPM test process and its
# children have exited. What honours TMPDIR lands there: the shell scripts and Go programs tests start, and
# SQLite's own temporary files.
#
# Foundation on macOS ignores TMPDIR: `FileManager.default.temporaryDirectory` and `NSTemporaryDirectory()` stay the
# per-user `/var/folders/…/T`. So the Swift tests' stores never came here; they keep themselves tidy instead, each
# in a fresh directory of its own under `<that directory>/ppt/`, removed with the store or when the test
# process exits (`SQLiteTestFiles`, Sources/PlainpostTestSupport). A run through this script is not slower than plain
# `swift test` for that reason alone: both used the same shared temp directory, and its `Audit/` folder, which every
# store's audit recovery listed, made both slow as it grew.
# /private/tmp on macOS (a short path, outside the per-user /var/folders); $TMPDIR or /tmp elsewhere.
if [ "$(uname -s)" = Darwin ]; then default_temporary_parent=/private/tmp; else default_temporary_parent="${TMPDIR:-/tmp}"; fi
temporary_parent="${PLAINPOST_TEST_TMP_PARENT:-$default_temporary_parent}"
test_temporary_directory="$(mktemp -d "${temporary_parent%/}/ppst.XXXXXX")"

# The hang watchdog (issue #115): a run whose output stops for this many seconds is sampled and stopped (exit 124),
# not left until an outer limit. 0 turns it off. No single test, and no build step, is silent this long.
stall_limit="${PLAINPOST_TEST_STALL_SECONDS:-600}"
case "$stall_limit" in '' | *[!0-9]*)
    echo "swift-test-isolated.sh: PLAINPOST_TEST_STALL_SECONDS must be a whole number of seconds" >&2
    exit 2 ;;
esac
watch_directory="$(mktemp -d "${temporary_parent%/}/ppsw.XXXXXX")"
swift_test_pid=""

descendants() {
    local child
    for child in $(pgrep -P "$1" 2>/dev/null); do
        echo "$child"
        descendants "$child"
    done
}

stop_test_processes() {
    local pids
    [ -n "$swift_test_pid" ] || return 0
    pids="$(descendants "$swift_test_pid")"
    kill -KILL $pids "$swift_test_pid" 2>/dev/null || true
}

cleanup() {
    stop_test_processes
    rm -rf -- "$test_temporary_directory" "$watch_directory"
}
trap cleanup EXIT
# A background job ignores Ctrl-C in a script, so the script passes it on.
trap 'exit 130' INT
trap 'exit 143' TERM

# `--skip-build` (passed on to `swift test`): the caller has just built (`Scripts/build-core.sh` and
# `swift build --build-tests`), as a driver running many filters one after another does. Neither the core's
# staleness check (~2 s) nor SwiftPM's no-op build (~10 s) runs again; the runs test what was built, so a source
# edited since is not in them. Without it (the default) both run, and a run always tests the current sources.
skip_build=false
for argument in "$@"; do [ "$argument" = --skip-build ] && skip_build=true; done

if $skip_build; then
    repo_root="$(cd -P "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
    [ -d "$repo_root/Build/PlainpostCore.xcframework" ] || {
        echo "swift-test-isolated.sh: --skip-build needs a built core; run Scripts/build-core.sh and swift build --build-tests first" >&2
        exit 2
    }
else
    # The Go mail core first (Spec A, A8): Package.swift links Build/PlainpostCore.xcframework, and a no-op
    # when it is current.
    "$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)/build-core.sh"
fi
# NSUnbufferedIO: without it `swift test` passes on xctest's output only when the run ends, so the watchdog would see
# nothing and a log would name a test long finished as the one that stopped.
if [ "$stall_limit" -eq 0 ]; then
    TMPDIR="$test_temporary_directory/" NSUnbufferedIO=YES swift test "$@"
    exit
fi

(
    TMPDIR="$test_temporary_directory/" NSUnbufferedIO=YES swift test "$@" &
    echo $! >"$watch_directory/pid"
    status=0
    wait $! || status=$?
    echo "$status" >"$watch_directory/status"
) 2>&1 | tee "$watch_directory/output" &
pipeline_pid=$!
until [ -s "$watch_directory/pid" ] || ! kill -0 "$pipeline_pid" 2>/dev/null; do sleep 0.1; done
swift_test_pid="$(cat "$watch_directory/pid" 2>/dev/null || true)"

report_stall() {
    local hang_directory pids pid command samples=0
    hang_directory="${PLAINPOST_TEST_HANG_DIR:-$temporary_parent}"
    hang_directory="${hang_directory%/}/ppst-hang-$(date +%Y%m%d-%H%M%S)-$$"
    mkdir -p "$hang_directory"
    {
        echo
        echo "swift-test-isolated.sh: no test output for ${stall_limit} s; stopping the run (PLAINPOST_TEST_STALL_SECONDS)."
        echo "Last test line: $(grep -E "^Test (Case|Suite) " "$watch_directory/output" | tail -1)"
    } >&2
    pids="$(descendants "$swift_test_pid")"
    for pid in $pids; do
        command="$(ps -o command= -p "$pid" 2>/dev/null || true)"
        echo "  pid $pid: ${command:0:160}" >&2
        case "$command" in *xctest*) ;; *) continue ;; esac
        command -v sample >/dev/null 2>&1 || continue
        if sample "$pid" 3 -file "$hang_directory/sample-$pid.txt" >/dev/null 2>&1; then
            samples=$((samples + 1))
            echo "--- stacks of pid $pid (full sample: $hang_directory/sample-$pid.txt)" >&2
            sed -n '/^Call graph:/,/^Total number in stack/p' "$hang_directory/sample-$pid.txt" \
                | sed -E 's/ +\[0x[0-9a-f]+\]//; s/\(in [^)]*\) \+ [0-9]+ *//' | cut -c1-220 | head -n 400 >&2
        fi
    done
    cp "$watch_directory/output" "$hang_directory/output.txt"
    [ "$samples" -gt 0 ] || echo "  (no xctest process to sample)" >&2
    echo "swift-test-isolated.sh: evidence kept in $hang_directory" >&2
    stop_test_processes
}

last_size=-1
last_change=$SECONDS
stalled=false
# Until `swift test` exits (its status file), not until the pipe closes: a process a test left running may hold it.
while [ ! -s "$watch_directory/status" ] && kill -0 "$pipeline_pid" 2>/dev/null; do
    sleep 1
    size="$(wc -c <"$watch_directory/output" | tr -d ' ')"
    if [ "$size" != "$last_size" ]; then
        last_size="$size"
        last_change=$SECONDS
    elif [ $((SECONDS - last_change)) -ge "$stall_limit" ]; then
        stalled=true
        report_stall
        break
    fi
done
if ! $stalled; then swift_test_pid=""; fi
for _ in 1 2 3 4 5 6 7 8 9 10; do kill -0 "$pipeline_pid" 2>/dev/null || break; sleep 0.5; done
kill "$pipeline_pid" 2>/dev/null || true
wait "$pipeline_pid" 2>/dev/null || true
if $stalled; then
    exit 124
fi
exit "$(cat "$watch_directory/status" 2>/dev/null || echo 1)"
