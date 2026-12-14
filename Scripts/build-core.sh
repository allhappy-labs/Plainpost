#!/usr/bin/env bash
# Builds the Go mail core's C archive into Build/PlainpostCore.xcframework (Spec A, A8:
# docs/plans/2026-11-07-shared-mail-core-spec.md), when its sources changed since the last build.
#
#   Scripts/build-core.sh            build if stale (a no-op in well under a second when current)
#   Scripts/build-core.sh --force    rebuild
#   Scripts/build-core.sh --check    exit 1 if stale, without building
#   Scripts/build-core.sh --xcode-phase
#                                    the Xcode projects' "Build the Go core" phase: silent when current; when stale it
#                                    rebuilds and then fails the build, because Xcode copied the old archive before
#                                    the phase ran. The schemes' build pre-action runs this script first, so the phase
#                                    normally finds the core current.
#
# Slices: ios-arm64, ios-arm64-simulator, macos-arm64. Each is `go build -buildmode=c-archive -trimpath`
# of Services/PlainpostGo/core/cmd/libplainpostcore with the tags "libsqlite3 sqlite_omit_load_extension",
# UNSTRIPPED: a `-s -w` archive leaves the app's dSYM without Go debug info, and Xcode strips the final
# binary anyway, so the app is the same size (docs/research/2026-11-07-core-spike-results.md, C2). The
# compiler is Xcode's clang (xcrun) with -isysroot and a 26.0 minimum OS. The xcframework's headers are
# pp_core.h (the A2 ABI) and a module map for the Swift module PlainpostCoreC.
#
# Staleness: a SHA-256 over every non-test file of the Go packages the archive builds from (go list
# -deps, inside the module), go.mod, go.sum, this script, the Go version and the Xcode SDK versions,
# stored in Build/PlainpostCore.stamp. Build/ is git-ignored. The stamp hashes file contents and paths
# relative to the module only, never how this script or the checkout was reached: `Scripts/build-core.sh`,
# the iOS project's `$SRCROOT/../../Scripts/build-core.sh` and a path through a symlinked checkout agree
# (Scripts/test-build-core.sh checks each). Package.swift's manifest stops with "Run Scripts/build-core.sh"
# while the xcframework is missing, so a fresh checkout's first `swift build` fails loudly until this has
# run once.
set -euo pipefail

root="$(cd -P "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
module="$root/Services/PlainpostGo"
package="./core/cmd/libplainpostcore"
tags="libsqlite3 sqlite_omit_load_extension"
out="$root/Build"
xcframework="$out/PlainpostCore.xcframework"
# Not libplainpostcore.a: on a case-insensitive volume that is the same file as SwiftPM's libPlainpostCore.a (the
# PlainpostCore Swift library) in the build products folder, and whichever is copied last wins.
archive="libplainpostgocore"
stamp_file="$out/PlainpostCore.stamp"
min_os="26.0"

mode=build
case "${1:-}" in
  "") ;;
  --force) mode=force ;;
  --check) mode=check ;;
  --xcode-phase) mode=xcode-phase ;;
  -h|--help) awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"; exit 0 ;;
  *) echo "usage: $0 [--force|--check|--xcode-phase]" >&2; exit 2 ;;
esac

# Xcode's Run Script phases get a short PATH and the app target's build settings in the environment.
export PATH="$PATH:/opt/homebrew/bin:/usr/local/go/bin:/usr/local/bin:$HOME/go/bin"
unset SDKROOT MACOSX_DEPLOYMENT_TARGET IPHONEOS_DEPLOYMENT_TARGET TVOS_DEPLOYMENT_TARGET \
  WATCHOS_DEPLOYMENT_TARGET XROS_DEPLOYMENT_TARGET CC CXX LD CFLAGS LDFLAGS CPATH LIBRARY_PATH 2>/dev/null || true
command -v go >/dev/null || { echo "build-core.sh: go isn't on PATH" >&2; exit 1; }
command -v xcrun >/dev/null || { echo "build-core.sh: xcrun isn't on PATH (Xcode is required)" >&2; exit 1; }

content_hash() { shasum -a 256 <"$1" | cut -d' ' -f1; }

compute_stamp() {
  local module_path packages relative
  # The module's own packages the archive builds from, by import path (so as directories relative to the
  # module, whatever path reached it); third-party code is pinned by go.sum.
  module_path="$(cd "$module" && GOFLAGS= go list -m)"
  packages="$(cd "$module" && CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 GOFLAGS= go list -deps -tags "$tags" \
    -f '{{if not .Standard}}{{.ImportPath}}{{end}}' "$package" | grep -F "$module_path/" | sort -u)"
  {
    echo "go: $(cd "$module" && go version)"
    for sdk in iphoneos iphonesimulator macosx; do echo "$sdk: $(xcrun -sdk "$sdk" --show-sdk-build-version)"; done
    echo "clang: $(xcrun -sdk macosx -f clang)"
    echo "build-core.sh: $(content_hash "$root/Scripts/build-core.sh")"
    for file in go.mod go.sum; do echo "$file: $(content_hash "$module/$file")"; done
    for import_path in $packages; do
      relative="${import_path#"$module_path"/}"
      (
        cd "$module/$relative"
        find . -maxdepth 1 -type f \( -name '*.go' -o -name '*.c' -o -name '*.h' -o -name '*.s' -o -name '*.m' \) \
          ! -name '*_test.go' -print0 | sort -z | xargs -0 shasum -a 256 | sed "s|  \./|  $relative/|"
      )
    done
  } | shasum -a 256 | cut -d' ' -f1
}

stamp="$(compute_stamp)"
if [ "$mode" != force ] && [ -d "$xcframework" ] && [ -f "$stamp_file" ] && [ "$(cat "$stamp_file")" = "$stamp" ]; then
  [ "$mode" = check ] || [ "$mode" = xcode-phase ] || echo "build-core.sh: Build/PlainpostCore.xcframework is current"
  exit 0
fi
if [ "$mode" = check ]; then
  echo "build-core.sh: Build/PlainpostCore.xcframework is missing or stale; run Scripts/build-core.sh" >&2
  exit 1
fi

# One build at a time per checkout (an Xcode Run Script phase and a test script can overlap). The lock is a
# directory (mkdir is atomic) holding its owner's pid. A lock whose owner is no longer running is a crashed
# build's and is taken over; a live owner is waited for, up to 15 minutes, and then this build gives up rather
# than build alongside it. Only the owner removes the lock.
mkdir -p "$out"
lock="$out/.build-core.lock"
owns_lock=0
work="$out/.core-build.$$"
release_lock() {
  rm -rf "$work"
  if [ "$owns_lock" = 1 ] && [ "$(cat "$lock/pid" 2>/dev/null)" = "$$" ]; then rm -rf "$lock"; fi
}
trap release_lock EXIT
take_lock() {
  local owner stale
  # BUILD_CORE_LOCK_WAIT_SECONDS shortens the wait for Scripts/test-build-core.sh.
  for _ in $(seq 1 $((${BUILD_CORE_LOCK_WAIT_SECONDS:-900} * 2))); do
    if mkdir "$lock" 2>/dev/null; then
      echo "$$" >"$lock/pid"
      owns_lock=1
      return 0
    fi
    owner="$(cat "$lock/pid" 2>/dev/null || true)"
    # No pid yet: the owner is between its mkdir and its write; only a pid-less lock a minute old is stale.
    if { [ -n "$owner" ] && ! ps -p "$owner" >/dev/null 2>&1; } ||
      { [ -z "$owner" ] && [ -n "$(find "$lock" -maxdepth 0 -mmin +1 2>/dev/null)" ]; }; then
      # Move the stale lock aside first, so two waiters can't both remove it, then check it's still the one
      # judged stale (not a fresh lock another waiter took meanwhile); if not, put it back.
      stale="$lock.stale.$$"
      if mv "$lock" "$stale" 2>/dev/null; then
        if [ "$(cat "$stale/pid" 2>/dev/null || true)" = "$owner" ]; then
          echo "build-core.sh: took over the lock of a build that is no longer running (pid ${owner:-none})" >&2
          rm -rf "$stale"
        else
          mv "$stale" "$lock" 2>/dev/null || rm -rf "$stale"
        fi
      fi
      continue
    fi
    sleep 0.5
  done
  return 1
}
take_lock || {
  echo "build-core.sh: another build (pid $(cat "$lock/pid" 2>/dev/null || echo unknown)) still holds $lock; gave up waiting" >&2
  exit 1
}
# Another build may have finished while this one waited.
if [ "$mode" != force ] && [ -d "$xcframework" ] && [ -f "$stamp_file" ] && [ "$(cat "$stamp_file")" = "$stamp" ]; then
  echo "build-core.sh: Build/PlainpostCore.xcframework is current"
  exit 0
fi

started=$SECONDS
build_slice() { # build_slice <slice> <sdk> <goos> <min-version flag>
  local slice="$1" sdk="$2" goos="$3" min_flag="$4"
  local cc sysroot dir
  cc="$(xcrun -sdk "$sdk" -f clang)"
  sysroot="$(xcrun -sdk "$sdk" --show-sdk-path)"
  dir="$work/$slice"
  mkdir -p "$dir/Headers"
  (
    cd "$module"
    CGO_ENABLED=1 GOOS="$goos" GOARCH=arm64 CC="$cc" CXX="$(xcrun -sdk "$sdk" -f clang++)" GOFLAGS= \
      CGO_CFLAGS="-arch arm64 -isysroot $sysroot $min_flag -O2 -g" \
      CGO_LDFLAGS="-arch arm64 -isysroot $sysroot $min_flag" \
      go build -buildmode=c-archive -trimpath -tags "$tags" -o "$dir/$archive.a" "$package"
  )
  # The ABI header must agree with what cgo exported: compiling cgo's own header (which declares every
  # //export, after including pp_core.h) fails on any prototype that differs from pp_core.h's.
  "$cc" -arch arm64 -isysroot "$sysroot" $min_flag -fsyntax-only -Werror -x c \
    -I "$module/core/cmd/libplainpostcore" "$dir/$archive.h"
  rm "$dir/$archive.h"
  cp "$module/core/cmd/libplainpostcore/pp_core.h" "$dir/Headers/"
  cat >"$dir/Headers/module.modulemap" <<'EOF'
module PlainpostCoreC {
    header "pp_core.h"
    link "resolv"
    link "sqlite3"
    link framework "CoreFoundation"
    link framework "Security"
    export *
}
EOF
}

build_slice ios-arm64 iphoneos ios "-mios-version-min=$min_os" &
device=$!
build_slice ios-arm64-simulator iphonesimulator ios "-mios-simulator-version-min=$min_os" &
simulator=$!
build_slice macos-arm64 macosx darwin "-mmacosx-version-min=$min_os" &
mac=$!
status=0
for job in $device $simulator $mac; do wait "$job" || status=1; done
[ "$status" = 0 ] || { echo "build-core.sh: a slice failed to build" >&2; exit 1; }

args=()
for slice in ios-arm64 ios-arm64-simulator macos-arm64; do
  args+=(-library "$work/$slice/$archive.a" -headers "$work/$slice/Headers")
done
xcodebuild -create-xcframework "${args[@]}" -output "$work/PlainpostCore.xcframework" >/dev/null
rm -rf "$xcframework"
mv "$work/PlainpostCore.xcframework" "$xcframework"
echo "$stamp" >"$stamp_file"
for slice in ios-arm64 ios-arm64-simulator macos-arm64; do
  library="$(find "$xcframework" -path "*$slice*" -name "$archive.a" | head -1)"
  printf 'build-core.sh: %-20s %6.1f MB\n' "$slice" "$(echo "$(stat -f %z "$library") / 1048576" | bc -l)"
done
echo "build-core.sh: built Build/PlainpostCore.xcframework in $((SECONDS - started)) s"
if [ "$mode" = xcode-phase ]; then
  echo "error: Scripts/build-core.sh rebuilt Build/PlainpostCore.xcframework after Xcode had already copied the old one: build again to link the new core"
  exit 1
fi
