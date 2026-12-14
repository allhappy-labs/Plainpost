#!/usr/bin/env bash
# Pins where Central's origins may be written in tracked files. The origin is
# configuration, never code: switching Central to another domain changes only
# the Node's PLAINPOST_NODE_CENTRAL_API_URL and the apps' PLAINPOST_CENTRAL_ORIGIN
# build setting (Config/PlainpostCentral.xcconfig).
#   - neither known origin is written in Swift or Go sources, Info.plists or
#     the packaging scripts; tests, fixtures, docs and deploy config may name them;
#   - the shared xcconfig defines PLAINPOST_CENTRAL_ORIGIN.
# docs/superpowers/ holds dated history and is not scanned.
# Usage: test-central-origin-contract.sh [--self-test]
set -euo pipefail

# Spelled from parts so this script never matches itself.
CURRENT_HOST="plainpost-api.""olhapi.com"
HOSTED_HOST="api.plainpost"".dev"
XCCONFIG="Config/PlainpostCentral.xcconfig"

# Paths (case patterns; * also matches /) where an origin may appear.
origin_allowed() {
  case "$1" in
    "$XCCONFIG") return 0 ;;
    Deploy/sync-node/compose.yml | Deploy/sync-node/env.example | Deploy/sync-node/env.unraid.example) return 0 ;;
    Deploy/central/* | Deploy/hosted/*) return 0 ;;
    # The Node bench stack impersonates the hosted Central origin on its own network (compose alias,
    # PLAINPOST_NODE_CENTRAL_API_URL, and the edge certificate's SAN in bench-node.sh): deploy config.
    Deploy/bench/* | Scripts/bench-node.sh) return 0 ;;
    Protocol/*/fixtures/*) return 0 ;;
    *_test.go | */testdata/* | Tests/* | Scripts/test-* | *.md) return 0 ;;
  esac
  return 1
}


# check_literal <literal> <allow-function>; prints violating files, returns 1 if any.
check_literal() {
  local literal="$1" allow="$2" file bad=0
  while IFS= read -r file; do
    [ -n "$file" ] || continue
    if ! "$allow" "$file"; then
      echo "central origin contract FAIL: '$literal' not allowed in $file" >&2
      bad=1
    fi
  done < <(git grep -l -F -e "$literal" -- . ':(exclude)docs/superpowers' || true)
  return "$bad"
}

run_check() {
  local rc=0
  check_literal "$CURRENT_HOST" origin_allowed || rc=1
  check_literal "$HOSTED_HOST" origin_allowed || rc=1
  if ! grep -Eq '^PLAINPOST_CENTRAL_ORIGIN = https:/\$\(\)/[a-z0-9.-]+(:[0-9]+)?$' "$XCCONFIG" 2>/dev/null; then
    echo "central origin contract FAIL: $XCCONFIG does not define PLAINPOST_CENTRAL_ORIGIN as https:/\$()/<host>" >&2
    rc=1
  fi
  return "$rc"
}

self_test() {
  local script
  script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/$(basename "${BASH_SOURCE[0]}")"
  tmp="$(mktemp -d)"
  trap 'rm -rf "${tmp:-}"' EXIT
  (
    cd "$tmp"
    local out rc
    git init -q .
    mkdir -p Config Services/PlainpostGo/internal/node/config Sources/Bad docs/superpowers
    echo 'PLAINPOST_CENTRAL_ORIGIN = https:/$()/'"$CURRENT_HOST" >"$XCCONFIG"
    echo "https://$HOSTED_HOST" >Services/PlainpostGo/internal/node/config/config_test.go
    echo "https://$CURRENT_HOST" >notes.md
    echo "$HOSTED_HOST" >docs/superpowers/history.md
    git add -A
    if ! "$script" >/dev/null 2>&1; then echo "self-test: allowed files must pass" >&2; exit 1; fi

    for literal in "$CURRENT_HOST" "$HOSTED_HOST"; do
      for bad in Sources/Bad/origin.swift Services/PlainpostGo/internal/node/config/config.go; do
        echo "https://$literal" >"$bad"
        git add -A
        set +e
        out="$("$script" 2>&1)"
        rc=$?
        set -e
        if [ "$rc" -ne 1 ] || ! grep -q "$bad" <<<"$out"; then
          echo "self-test: origin literal in $bad not rejected: rc=$rc out=$out" >&2
          exit 1
        fi
        rm -f "$bad"; git add -A
      done
    done

    git rm -q -f "$XCCONFIG"
    set +e
    out="$("$script" 2>&1)"
    rc=$?
    set -e
    if [ "$rc" -ne 1 ] || ! grep -q 'does not define PLAINPOST_CENTRAL_ORIGIN' <<<"$out"; then
      echo "self-test: missing xcconfig not rejected: rc=$rc out=$out" >&2
      exit 1
    fi
  )
  echo "central origin contract self-test PASS"
}

if [ "${1:-}" = "--self-test" ]; then
  self_test
  exit 0
fi

if run_check; then
  echo "central origin contract PASS"
else
  exit 1
fi
