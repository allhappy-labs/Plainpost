#!/usr/bin/env bash
# Checks Scripts/build-core.sh's stamp and lock (Spec A, A8):
#   - the stamp is the same whichever path runs the script: every invocation the repo uses (the root-relative
#     path, `bash …`, the iOS project's $SRCROOT/../../Scripts/build-core.sh, an absolute path from another
#     directory) and a path through a symlink to the checkout (as ~/.t3/worktrees/Plainpost/<id> is), so
#     `--check` passes for each right after one build;
#   - a lock whose owner is no longer running is taken over, and only its owner removes it;
#   - a lock a running build holds is waited for, then given up on, and left in place.
# It builds the core once if it's stale (seconds when Go's build cache is warm) and rebuilds it once (--force).
set -euo pipefail

repo="$(cd -P "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo"
failures=0
fail() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }
pass() { echo "ok   $*"; }

Scripts/build-core.sh >/dev/null

link="$repo/Build/.test-build-core-link"
rm -f "$link"
ln -s "$repo" "$link"
trap 'rm -f "$link"' EXIT

check() { # check <label> <command…>
  local label="$1"
  shift
  if "$@" --check >/dev/null 2>&1; then pass "--check via $label"; else fail "--check via $label: the stamp differs"; fi
}
check "Scripts/build-core.sh" Scripts/build-core.sh
check "bash Scripts/build-core.sh" bash Scripts/build-core.sh
check "the iOS project's \$SRCROOT/../../Scripts" "$repo/Apps/PlainpostiOS/../../Scripts/build-core.sh"
check "the Mac project's \$SRCROOT/Scripts" "$repo/Scripts/build-core.sh"
check "an absolute path from /" env -C / "$repo/Scripts/build-core.sh"
check "a symlinked checkout" "$link/Scripts/build-core.sh"
check "a symlinked checkout as the working directory" env -C "$link" PWD="$link" Scripts/build-core.sh
check "a symlinked checkout's iOS project path" "$link/Apps/PlainpostiOS/../../Scripts/build-core.sh"
t3_link="$HOME/.t3/worktrees/Plainpost/$(basename "$repo")"
if [ -L "$t3_link" ] || [ -L "$(dirname "$t3_link")" ]; then
  [ -x "$t3_link/Scripts/build-core.sh" ] && check "the T3 symlink $t3_link" "$t3_link/Scripts/build-core.sh"
fi

lock="$repo/Build/.build-core.lock"
[ ! -e "$lock" ] || { fail "a lock is left over before the lock checks: $lock"; exit 1; }

# A stale lock: its owner has exited.
sh -c 'exit 0' &
dead=$!
wait "$dead" || true
mkdir "$lock"
echo "$dead" >"$lock/pid"
if output="$(Scripts/build-core.sh --force 2>&1)" && [ ! -e "$lock" ] && grep -q "took over the lock" <<<"$output"; then
  pass "a dead owner's lock is taken over and released"
else
  fail "a dead owner's lock: $output"
  rm -rf "$lock"
fi

# A live owner's lock: wait, give up, leave it alone.
sleep 300 &
alive=$!
mkdir "$lock"
echo "$alive" >"$lock/pid"
if BUILD_CORE_LOCK_WAIT_SECONDS=2 Scripts/build-core.sh --force >/dev/null 2>&1; then
  fail "a build ran while a live owner (pid $alive) held the lock"
elif [ "$(cat "$lock/pid" 2>/dev/null)" != "$alive" ]; then
  fail "a waiting build removed or replaced a live owner's lock"
else
  pass "a live owner's lock is waited for and left in place"
fi
kill "$alive" 2>/dev/null || true
rm -rf "$lock"
Scripts/build-core.sh --check || fail "the core isn't current after the lock checks"

[ "$failures" = 0 ] || { echo "$failures check(s) failed" >&2; exit 1; }
echo "build-core.sh stamp and lock: all checks passed"
