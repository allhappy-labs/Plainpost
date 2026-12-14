#!/usr/bin/env bash
# Runs the shared SwiftPM test targets (Tests/PlainpostUITests, Tests/PlainpostCalendarPresentationTests)
# on the iOS simulator, so their `#if os(iOS)` branches and every unguarded test run on the iPhone's
# platform too. The same files run on the Mac with `swift test`.
#
#   Scripts/test-shared-ios.sh [build|test] [xcodebuild args…]
#       build   build-for-testing for a generic iOS Simulator (no simulator needed)
#       test    (default) test on the simulator, through sim-lock
#   e.g. Scripts/test-shared-ios.sh test -only-testing:PlainpostUITests/MailLabelsViewModelTests
#
# Environment: SIMULATOR_ID (default the shared iPhone 17 Pro D17101C9-…), DERIVED_DATA (default
# $STAGE/../dd), TARGETS (default "PlainpostUITests PlainpostCalendarPresentationTests"), STAGE (default
# $TMPDIR/plainpost-shared-ios-<checkout hash>/src: one per checkout, so sessions in different worktrees
# don't build over each other's copy).
#
# It builds from a copy of the working tree (tracked and untracked, not ignored files) in $STAGE: the
# simulator can't read ~/Documents or an external volume, where checkouts live, and many tests read
# their sources through #filePath.
#
# The repo root also holds the Mac app's Plainpost.xcodeproj, which xcodebuild would pick over
# Package.swift, so this writes the package's own workspace and a scheme with only the shared test
# targets under .swiftpm/ (git-ignored): the package's full scheme would also build the Mac-only
# executables, which don't compile for iOS.
set -euo pipefail

source="$(cd -P "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
mode="${1:-test}"
[ $# -gt 0 ] && shift
simulator="${SIMULATOR_ID:-D17101C9-01EB-488D-AFE1-58E6C089B853}"
tmp="${TMPDIR:-/tmp}"
checkout_key="$(printf '%s' "$source" | shasum -a 256 | cut -c1-12)"
repo="${STAGE:-${tmp%/}/plainpost-shared-ios-$checkout_key/src}"
derived="${DERIVED_DATA:-$(dirname "$repo")/dd}"

# The Go mail core first (Spec A, A8); its xcframework is git-ignored, so it is copied below explicitly.
"$source/Scripts/build-core.sh"

# The working tree's files (tracked and untracked, not ignored, not deleted), with their times kept so
# a rerun rebuilds only what changed; files that left the tree are dropped from the copy.
mkdir -p "$repo"
files="$(dirname "$repo")/files.txt"
(cd "$source" && comm -23 <(git -c core.quotePath=false ls-files -co --exclude-standard | sort -u) <(git -c core.quotePath=false ls-files -d | sort -u)) >"$files"
(cd "$source" && tar -cf - -T "$files") | tar -xpf - -C "$repo"
(cd "$repo" && find . -type f -not -path './.swiftpm/*' -not -path './Build/*' | sed 's|^\./||' | sort | comm -23 - "$files" \
  | while IFS= read -r stale; do rm -f "$stale"; done)
# Package.swift stops without this (a stale copy is replaced).
mkdir -p "$repo/Build"
rm -rf "$repo/Build/PlainpostCore.xcframework"
cp -Rp "$source/Build/PlainpostCore.xcframework" "$repo/Build/"

targets="${TARGETS:-PlainpostUITests PlainpostCalendarPresentationTests}"
scheme=PlainpostSharedTests-iOS

workspace="$repo/.swiftpm/xcode/package.xcworkspace"
mkdir -p "$workspace" "$repo/.swiftpm/xcode/xcshareddata/xcschemes"
cat >"$workspace/contents.xcworkspacedata" <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<Workspace version = "1.0">
   <FileRef location = "self:"></FileRef>
</Workspace>
EOF

reference() {
  cat <<EOF
               <BuildableReference
                  BuildableIdentifier = "primary"
                  BlueprintIdentifier = "$1"
                  BuildableName = "$1"
                  BlueprintName = "$1"
                  ReferencedContainer = "container:">
               </BuildableReference>
EOF
}
{
  cat <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<Scheme LastUpgradeVersion = "2600" version = "1.7">
   <BuildAction parallelizeBuildables = "YES" buildImplicitDependencies = "YES">
      <BuildActionEntries>
EOF
  for target in $targets; do
    echo '         <BuildActionEntry buildForTesting = "YES" buildForRunning = "NO" buildForProfiling = "NO" buildForArchiving = "NO" buildForAnalyzing = "NO">'
    reference "$target"
    echo '         </BuildActionEntry>'
  done
  cat <<'EOF'
      </BuildActionEntries>
   </BuildAction>
   <TestAction buildConfiguration = "Debug" shouldUseLaunchSchemeArgsEnv = "YES">
      <Testables>
EOF
  for target in $targets; do
    echo '         <TestableReference skipped = "NO">'
    reference "$target"
    echo '         </TestableReference>'
  done
  cat <<'EOF'
      </Testables>
   </TestAction>
   <LaunchAction buildConfiguration = "Debug" launchStyle = "0" debugDocumentVersioning = "YES">
   </LaunchAction>
</Scheme>
EOF
} >"$repo/.swiftpm/xcode/xcshareddata/xcschemes/$scheme.xcscheme"

common=(-workspace "$workspace" -scheme "$scheme" -derivedDataPath "$derived" -skipPackagePluginValidation)
cd "$repo"
case "$mode" in
  build)
    exec xcodebuild build-for-testing "${common[@]}" -destination 'generic/platform=iOS Simulator' \
      CODE_SIGNING_ALLOWED=NO EXCLUDED_ARCHS=x86_64 "$@"
    ;;
  test)
    exec sim-lock xcodebuild test "${common[@]}" -destination "platform=iOS Simulator,id=$simulator" "$@"
    ;;
  *)
    echo "usage: $0 [build|test] [xcodebuild args…]" >&2
    exit 2
    ;;
esac
