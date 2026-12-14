#!/usr/bin/env bash
# The iPhone app's own unit-test target (Apps/PlainpostiOS, PlainpostTests).
#
#   Scripts/test-ios-app.sh build [xcodebuild args…]   build-for-testing for a generic iOS Simulator: compiles the
#                                                      app and PlainpostTests (no simulator needed). The contract
#                                                      gate runs this, so the target can't stop compiling unnoticed.
#   Scripts/test-ios-app.sh test  [xcodebuild args…]   (default) run PlainpostTests on a simulator, through sim-lock
#   e.g. Scripts/test-ios-app.sh test -only-testing:PlainpostTests/HeldSendRowTests
#
# Environment: SIMULATOR_ID (default Plainpost Sim 3, 5ADF9671-…; D17101C9 is kept for timing work),
# DERIVED_DATA (default $TMPDIR/plainpost-ios-app-<checkout hash>/dd, one per checkout).
set -euo pipefail

root="$(cd -P "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
mode="${1:-test}"
[ $# -gt 0 ] && shift
simulator="${SIMULATOR_ID:-5ADF9671-C41C-4895-9858-C8206909D03F}"
tmp="${TMPDIR:-/tmp}"
derived="${DERIVED_DATA:-${tmp%/}/plainpost-ios-app-$(printf '%s' "$root" | shasum -a 256 | cut -c1-12)/dd}"

# The Go mail core first: the app links Build/PlainpostCore.xcframework.
"$root/Scripts/build-core.sh"

project=(-project "$root/Apps/PlainpostiOS/Plainpost.xcodeproj" -scheme Plainpost -configuration Debug -derivedDataPath "$derived")
case "$mode" in
  build)
    exec xcodebuild build-for-testing "${project[@]}" -destination 'generic/platform=iOS Simulator' "$@" ;;
  test)
    exec sim-lock xcodebuild test "${project[@]}" -destination "platform=iOS Simulator,id=$simulator" \
      -only-testing:PlainpostTests "$@" ;;
  *)
    echo "usage: $0 [build|test] [xcodebuild args…]" >&2; exit 64 ;;
esac
