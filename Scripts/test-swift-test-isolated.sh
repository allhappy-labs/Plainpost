#!/usr/bin/env bash
set -euo pipefail

script_directory="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
fixture="$(mktemp -d /private/tmp/ppst-contract.XXXXXX)"
trap 'rm -rf -- "$fixture"' EXIT
mkdir "$fixture/bin"
cat >"$fixture/bin/swift" <<'SWIFT'
#!/bin/sh
[ "$1" = test ] || exit 90
printf x >"${TMPDIR}/fixture.sqlite-wal"
printf x >"${TMPDIR}/fixture.sqlite-shm"
exit "${FAKE_SWIFT_EXIT:-0}"
SWIFT
chmod +x "$fixture/bin/swift"

for expected in 0 17; do
    actual=0
    PATH="$fixture/bin:$PATH" \
        PLAINPOST_TEST_TMP_PARENT="$fixture" \
        FAKE_SWIFT_EXIT="$expected" \
        "$script_directory/swift-test-isolated.sh" --filter Fixture || actual=$?
    [ "$actual" -eq "$expected" ] || {
        printf 'expected exit %s, got %s\n' "$expected" "$actual" >&2
        exit 1
    }
    if find "$fixture" -maxdepth 1 -type d \( -name 'ppst.*' -o -name 'ppsw.*' \) | grep -q .; then
        printf 'isolated test temp directory survived exit %s\n' "$expected" >&2
        exit 1
    fi
done
# --skip-build reaches `swift test` (the fake fails without it) and the run still cleans up.
cat >"$fixture/bin/swift" <<'SWIFT'
#!/bin/sh
[ "$1" = test ] || exit 90
case " $* " in *" --skip-build "*) ;; *) exit 91 ;; esac
printf x >"${TMPDIR}/fixture.sqlite-wal"
SWIFT
chmod +x "$fixture/bin/swift"
PATH="$fixture/bin:$PATH" PLAINPOST_TEST_TMP_PARENT="$fixture" \
    "$script_directory/swift-test-isolated.sh" --skip-build --filter Fixture || {
    printf 'swift-test-isolated.sh --skip-build failed\n' >&2
    exit 1
}
if find "$fixture" -maxdepth 1 -type d -name 'ppst.*' | grep -q .; then
    printf 'isolated test temp directory survived --skip-build\n' >&2
    exit 1
fi
# The watchdog (issue #115): a run whose output stops is stopped with exit 124, names the last test line, keeps the
# evidence, leaves no test process behind and still cleans up.
cat >"$fixture/bin/swift" <<'SWIFT'
#!/bin/sh
[ "$1" = test ] || exit 90
echo "Test Case '-[FixtureTests.StallTests testNeverReturns]' started."
sleep 300 &
echo $! >"${FAKE_CHILD_PID_FILE}"
wait
SWIFT
chmod +x "$fixture/bin/swift"
started=$SECONDS
actual=0
PATH="$fixture/bin:$PATH" PLAINPOST_TEST_TMP_PARENT="$fixture" PLAINPOST_TEST_STALL_SECONDS=2 \
    PLAINPOST_TEST_HANG_DIR="$fixture/hangs" FAKE_CHILD_PID_FILE="$fixture/child.pid" \
    "$script_directory/swift-test-isolated.sh" --skip-build --filter Fixture >"$fixture/stall.out" 2>&1 || actual=$?
[ "$actual" -eq 124 ] || { printf 'stalled run: expected exit 124, got %s\n' "$actual" >&2; cat "$fixture/stall.out" >&2; exit 1; }
[ $((SECONDS - started)) -lt 30 ] || { printf 'stalled run took %s s to stop\n' $((SECONDS - started)) >&2; exit 1; }
grep -q "no test output for 2 s" "$fixture/stall.out" && grep -q "testNeverReturns" "$fixture/stall.out" || {
    printf 'stalled run did not report the stall and the last test\n' >&2; cat "$fixture/stall.out" >&2; exit 1; }
find "$fixture/hangs" -name output.txt | grep -q . || { printf 'stalled run kept no evidence\n' >&2; exit 1; }
if kill -0 "$(cat "$fixture/child.pid")" 2>/dev/null; then
    printf 'stalled run left its test process running\n' >&2
    exit 1
fi
if find "$fixture" -maxdepth 1 -type d \( -name 'ppst.*' -o -name 'ppsw.*' \) | grep -q .; then
    printf 'isolated test temp directory survived a stalled run\n' >&2
    exit 1
fi
printf 'isolated Swift test cleanup passed (success, failure, --skip-build and a stalled run)\n'
