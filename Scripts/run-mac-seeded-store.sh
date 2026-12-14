#!/usr/bin/env bash
# Builds the Debug Mac app and launches it over a seeded, temporary store
# (PLAINPOST_SEEDED_STORE=1, DEBUG only): two accounts of fixture mail, no
# network, keychain, PlainpostService or XPC. See docs/testing.md.
#
# The bundle is renamed "Plainpost Seeded" with its own bundle identifier, so
# its settings (UserDefaults) are its own and never the installed app's, and it
# can't be mistaken for the installed Plainpost. Nothing here stops, activates
# or otherwise touches the installed app or its service.
#
#   Scripts/run-mac-seeded-store.sh            build, then launch
#   Scripts/run-mac-seeded-store.sh --no-build launch the last build
#   Scripts/run-mac-seeded-store.sh --no-build -Plainpost.appearance light
#                                              anything after the first argument
#                                              goes to the app (here: Light mode)
#
# PLAINPOST_SEEDED_DERIVED_DATA overrides the build directory
# (default .build/compatible/mac-app-seeded). Prints the app's PID; quit it
# with ⌘Q in its window or `kill <pid>`.
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
derived="${PLAINPOST_SEEDED_DERIVED_DATA:-$root/.build/compatible/mac-app-seeded}"
bundle_id="com.marynavdovenko.Plainpost.debug-seeded"

build=1
if [[ "${1:-}" == "--no-build" ]]; then build=0; shift; fi
if [[ $build == 1 ]]; then
    "$root/Scripts/build-core.sh"
    xcodebuild -project "$root/Plainpost.xcodeproj" -scheme Plainpost -configuration Debug \
        -destination 'platform=macOS' -derivedDataPath "$derived" \
        CODE_SIGNING_ALLOWED=NO build -quiet
fi

app="$derived/Build/Products/Debug/Plainpost.app"
plist="$app/Contents/Info.plist"
[[ -f "$plist" ]] || { echo "No Debug build at $app" >&2; exit 1; }
/usr/libexec/PlistBuddy -c "Set :CFBundleIdentifier $bundle_id" "$plist"
/usr/libexec/PlistBuddy -c "Set :CFBundleName Plainpost Seeded" "$plist" 2>/dev/null \
    || /usr/libexec/PlistBuddy -c "Add :CFBundleName string Plainpost Seeded" "$plist"
codesign --force --sign - "$app" >/dev/null 2>&1

log="${TMPDIR:-/tmp}/plainpost-seeded-store.log"
PLAINPOST_SEEDED_STORE=1 nohup "$app/Contents/MacOS/Plainpost" "$@" >"$log" 2>&1 &
echo "Plainpost Seeded: pid $! (log $log)"
