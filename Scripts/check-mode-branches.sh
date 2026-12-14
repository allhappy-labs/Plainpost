#!/usr/bin/env bash
# The mode-branch ratchet (docs/plans/2026-11-19-core-account-registry-design.md, §3; issue #30).
#
#   Scripts/check-mode-branches.sh [--list] [--lower]
#       --list   print every counted line (path:line:text) before the verdict
#       --lower  write the current count to the baseline when it is below it (never raises it)
#
# Swift should not decide which mode (Direct or Node) handles a feature: the core's router does. This counts the
# Swift lines that branch on the mode today (`nodeBacked`, `isNodeAccount`, `case .node`) and fails when the count
# grows past the committed baseline (Scripts/check-mode-branches.baseline). A slice that removes branches lowers the
# baseline in the same commit (--lower). The baseline is a number, not a list: a refactor that only moves a branch
# keeps the count, and one that adds a branch has to put the decision in the core instead.
#
# Counted: non-test Swift under Sources/ and Apps/, tracked or untracked (not ignored). Left out: generated code
# (*/Generated/*), seeding (Sources/PlainpostNodeSeeding), test support (Sources/PlainpostTestSupport) and tests (any
# path containing "Tests"), and the trust v2 protocol (Sources/PlainpostAccountProtocol/TrustV2*.swift), whose `.node`
# is a trust-record kind, not a Direct/Node mode. Measured at 166 lines in 57 files on 2026-11-19 (the design's figure).
set -euo pipefail

repo="$(cd -P "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo"
baseline_file="Scripts/check-mode-branches.baseline"

list=0 lower=0
for argument in "$@"; do
  case "$argument" in
    --list) list=1 ;;
    --lower) lower=1 ;;
    -h|--help) awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"; exit 0 ;;
    *) echo "unknown option: $argument (see --help)" >&2; exit 2 ;;
  esac
done

# POSIX ERE (git grep -E has no \b everywhere): `case .node` followed by a non-identifier character or the line end.
pattern='nodeBacked|isNodeAccount|case \.node([^A-Za-z0-9_]|$)'

matches="$(git grep --untracked -n -E "$pattern" -- 'Sources/*.swift' 'Apps/*.swift' \
  ':!*/Generated/*' ':!Sources/PlainpostNodeSeeding/*' ':!Sources/PlainpostTestSupport/*' ':!Sources/PlainpostAccountProtocol/TrustV2*.swift' ':!*Tests*' || true)"
if [ -z "$matches" ]; then
  count=0 files=0
else
  count="$(printf '%s\n' "$matches" | wc -l | tr -d ' ')"
  files="$(printf '%s\n' "$matches" | cut -d: -f1 | sort -u | wc -l | tr -d ' ')"
fi

baseline="$(grep -vE '^[[:space:]]*(#|$)' "$baseline_file" | tr -d '[:space:]')"
case "$baseline" in
  ''|*[!0-9]*) echo "FAIL: $baseline_file must hold one integer (comment lines start with #), got '$baseline'" >&2; exit 2 ;;
esac

[ "$list" = 1 ] && [ -n "$matches" ] && printf '%s\n' "$matches"

if [ "$count" -gt "$baseline" ]; then
  echo "FAIL: $count Swift mode-branch lines in $files files, baseline $baseline (+$((count - baseline)))."
  echo "A new Direct/Node decision belongs in the core (core/nodeclient/router, core/policy/features), not in Swift:"
  echo "see CLAUDE.md, \"One implementation, two shells\". Run with --list to see every counted line."
  exit 1
fi
if [ "$count" -lt "$baseline" ]; then
  if [ "$lower" = 1 ]; then
    comments="$(grep -E '^[[:space:]]*#' "$baseline_file" || true)"
    { [ -z "$comments" ] || printf '%s\n' "$comments"; echo "$count"; } >"$baseline_file"
    echo "PASS: $count Swift mode-branch lines in $files files; baseline lowered from $baseline to $count."
  else
    echo "PASS: $count Swift mode-branch lines in $files files, below the baseline $baseline:" \
      "lower it in this commit (Scripts/check-mode-branches.sh --lower)."
  fi
  exit 0
fi
echo "PASS: $count Swift mode-branch lines in $files files (baseline $baseline)."
