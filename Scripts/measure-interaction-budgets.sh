#!/usr/bin/env bash
# The client-runtime design's §7.1 interaction budgets (#36) on Release builds, printed against the owner's numbers:
# archive and undo feedback ≤ 100 ms, typing to search results ≤ 150 ms, conversation open ≤ 150 ms, scroll step
# p95 ≤ 8.3 ms; load more per page is reported without one. On the Mac (the seeded store) and the iPhone (the fixture
# Sync Node on the shared iPhone 17 Pro simulator). Report only: nothing here fails on a budget yet (#36 wires the
# gates into the release gate once the Mac is quiet).
#
#   Scripts/measure-interaction-budgets.sh [mac|ios|both] [runs]     (default both, 3 runs)
#   sim-lock Scripts/measure-interaction-budgets.sh ios              the iPhone half needs the simulator's lock
#
# Each app runs its own driver (PLAINPOST_PERF_INTERACTIONS=1, InteractionBudgetProbe, shared code) and logs each
# interval's end (InteractionSignposts); Scripts/measure-inbox-interactions.sh --budgets (Mac) and
# Scripts/measure-ios-open.sh interactions (iPhone) run it and read the lines back.
#
# "Release" here is the Release configuration (-O, whole module, no testability) with DEBUG added to the Swift
# compilation conditions: the seeded store and the fixture Node only exist under DEBUG. Code under #if DEBUG on the
# measured paths runs too; the numbers are the optimised code's, not the shipping binary's exactly.
#
# Knobs (environment): BULK (Mac seeded messages, default 2000), OUT (default .build/perf/budgets-<timestamp>),
# PLAINPOST_PERF_DERIVED_DATA (default .build/perf), NO_BUILD=1 (measure the last build), KEEP_DB=1 (the iPhone
# half reuses its fixture database instead of seeding a fresh one), and the driver's
# PLAINPOST_PERF_ROUNDS, PLAINPOST_PERF_LOAD_MORE_PAGES, PLAINPOST_PERF_SCROLL_STEPS, PLAINPOST_PERF_SEARCH_QUERIES.
set -euo pipefail

root="$(cd -P "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
which="${1:-both}"
runs="${2:-3}"
out="${OUT:-$root/.build/perf/budgets-$(date +%Y%m%d-%H%M%S)}"
derived="${PLAINPOST_PERF_DERIVED_DATA:-$root/.build/perf}"
conditions='$(inherited) DEBUG'
mkdir -p "$out"
case "$which" in mac|ios|both) ;; *) echo "usage: $0 [mac|ios|both] [runs]" >&2; exit 2 ;; esac

{
  echo "commit $(git -C "$root" rev-parse --short HEAD)$(git -C "$root" diff --quiet HEAD || echo ' (dirty)')"
  echo "date $(TZ=Europe/Berlin date '+%Y-%m-%d %H:%M %Z')"
  echo "load $(sysctl -n vm.loadavg) on $(sysctl -n hw.ncpu) CPUs"
} > "$out/context.txt"

[[ "${NO_BUILD:-0}" == 1 ]] || "$root/Scripts/build-core.sh" >/dev/null

if [[ "$which" != ios ]]; then
  if [[ "${NO_BUILD:-0}" != 1 ]]; then
    xcodebuild -project "$root/Plainpost.xcodeproj" -scheme Plainpost -configuration Release -destination 'platform=macOS' \
      -derivedDataPath "$derived/mac-release" CODE_SIGNING_ALLOWED=NO "SWIFT_ACTIVE_COMPILATION_CONDITIONS=$conditions" \
      build -quiet
  fi
  app="$derived/mac-release/Build/Products/Release/Plainpost.app"
  # The seeded bundle's own identity, as Scripts/run-mac-seeded-store.sh gives the Debug one: its settings are its own.
  /usr/libexec/PlistBuddy -c "Set :CFBundleIdentifier com.marynavdovenko.Plainpost.debug-seeded" "$app/Contents/Info.plist"
  codesign --force --sign - "$app" >/dev/null 2>&1
  mac_dir="$(PLAINPOST_SEEDED_BULK="${BULK:-2000}" "$root/Scripts/measure-inbox-interactions.sh" --budgets "$app" "$out" "$runs" | tail -n 1)"
fi

if [[ "$which" != mac ]]; then
  if [[ "${NO_BUILD:-0}" != 1 ]]; then
    xcodebuild -project "$root/Apps/PlainpostiOS/Plainpost.xcodeproj" -scheme Plainpost -configuration Release \
      -sdk iphonesimulator -destination 'generic/platform=iOS Simulator' -derivedDataPath "$derived/ios-release" \
      "SWIFT_ACTIVE_COMPILATION_CONDITIONS=$conditions" build -quiet
  fi
  export APP="$derived/ios-release/Build/Products/Release-iphonesimulator/Plainpost.app" OUT="$out/ios" DB=interactions
  # A fresh fixture database each time: a kept one goes stale, and every run then times out waiting for the list.
  FRESH=$([[ "${KEEP_DB:-0}" == 1 ]] && echo 0 || echo 1) "$root/Scripts/measure-ios-open.sh" seed >/dev/null
  "$root/Scripts/measure-ios-open.sh" interactions "$runs" >/dev/null
fi

echo
cat "$out/context.txt"
[[ -n "${mac_dir:-}" ]] && { echo; cat "$mac_dir/budgets.txt"; }
[[ -f "$out/ios/interactions-budgets.txt" ]] && { echo; cat "$out/ios/interactions-budgets.txt"; }
echo
echo "logs: $out"
