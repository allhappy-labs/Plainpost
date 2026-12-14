#!/usr/bin/env bash
# Release app sizes and the Go core's archive slices (P7-0, gate G9; spec A's +25 MB budget).
#
#   Scripts/measure-app-size.sh [--ios-app PATH] [--mac-app PATH] [--out DIR]
#   Scripts/measure-app-size.sh --build-ios [--derived DIR] ...   # build the iPhone app in Release first
#   Scripts/measure-app-size.sh --dry-run ...                      # print what would run, run nothing
#   Scripts/measure-app-size.sh --help
#
# Without --ios-app, --build-ios builds Apps/PlainpostiOS's Plainpost scheme in Release for
# generic/platform=iOS, unsigned (CODE_SIGNING_ALLOWED=NO), into --derived (default <out>/DerivedData).
# The Mac app is measured only when --mac-app names a Release bundle (for example
# PLAINPOST_BUILD_CONFIGURATION=release Scripts/package-app-bundle.sh's .build/Plainpost.app).
#
# For each app: the bundle (du, KiB), its main executable, and that executable stripped (strip -x on a
# copy: what App Store thinning ships for one arm64 device, give or take). For the core: each slice of
# Build/PlainpostCore.xcframework (Scripts/build-core.sh runs first; a no-op when current), its archive
# and the archive's Go text and data (size -m totals). Prints key=value lines and writes them to
# <out>/app-size.txt. Compare a candidate with the pinned build's output; the core's contribution is
# the executable delta against a build without it (spec A's spike row).
set -euo pipefail
root="$(cd -P "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ios_app="" mac_app="" out="$PWD/output/app-size-$(date +%Y%m%d-%H%M%S)" derived="" build_ios=0 dry=0
while (($#)); do
  case "$1" in
    --ios-app) ios_app="$2"; shift 2 ;;
    --mac-app) mac_app="$2"; shift 2 ;;
    --out) out="$2"; shift 2 ;;
    --derived) derived="$2"; shift 2 ;;
    --build-ios) build_ios=1; shift ;;
    --dry-run) dry=1; shift ;;
    -h|--help) sed -n '2,19p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown argument: $1 (see --help)" >&2; exit 2 ;;
  esac
done
derived="${derived:-$out/DerivedData}"
build_cmd=(xcodebuild build -project "$root/Apps/PlainpostiOS/Plainpost.xcodeproj" -scheme Plainpost -configuration Release
  -destination generic/platform=iOS -derivedDataPath "$derived" CODE_SIGNING_ALLOWED=NO)
if ((dry)); then
  echo "$root/Scripts/build-core.sh"
  ((build_ios)) && [[ -z "$ios_app" ]] && echo "${build_cmd[*]}"
  echo "measure: ${ios_app:-${build_ios:+$derived/Build/Products/Release-iphoneos/Plainpost.app}} ${mac_app:-(no Mac app)} core slices -> $out/app-size.txt"
  exit 0
fi
mkdir -p "$out"
report="$out/app-size.txt"
: > "$report"
emit() { echo "$1=$2" | tee -a "$report"; }

"$root/Scripts/build-core.sh" >/dev/null
for slice in "$root"/Build/PlainpostCore.xcframework/*/; do
  name="$(basename "$slice")"
  archive="$(find "$slice" -name '*.a' -print -quit)"
  [[ -n "$archive" ]] || continue
  emit "core.$name.archive_bytes" "$(stat -f %z "$archive")"
  # size -m lists each object's sections; sum the __TEXT and __DATA* sections (no __DWARF).
  size -m "$archive" 2>/dev/null | awk -v n="$name" '
    /Section \(__TEXT,/ { t += $NF } /Section \(__DATA/ { d += $NF }
    END { printf "core.%s.text_bytes=%d\ncore.%s.data_bytes=%d\n", n, t, n, d }' | tee -a "$report"
done

if [[ -z "$ios_app" && $build_ios -eq 1 ]]; then
  "${build_cmd[@]}" > "$out/xcodebuild-ios.log" 2>&1 || { echo "iPhone Release build failed (see $out/xcodebuild-ios.log)" >&2; exit 4; }
  ios_app="$derived/Build/Products/Release-iphoneos/Plainpost.app"
fi
measure_app() {
  local label="$1" app="$2" exe
  [[ -d "$app" ]] || { echo "no app at $app" >&2; exit 2; }
  # An iPhone bundle keeps Info.plist at its root, a Mac bundle under Contents/. PlistBuddy prints "File Doesn't
  # Exist" on stdout for a missing file, so pick the plist by existence rather than by its exit status.
  if [[ -f "$app/Info.plist" ]]; then
    exe="$app/$(/usr/libexec/PlistBuddy -c 'Print :CFBundleExecutable' "$app/Info.plist")"
  else
    exe="$app/Contents/MacOS/$(/usr/libexec/PlistBuddy -c 'Print :CFBundleExecutable' "$app/Contents/Info.plist")"
  fi
  [[ -f "$exe" ]] || { echo "no executable at $exe" >&2; exit 2; }
  emit "$label.bundle_kib" "$(du -sk "$app" | cut -f1)"
  emit "$label.executable_bytes" "$(stat -f %z "$exe")"
  cp "$exe" "$out/$label.stripped"
  strip -x "$out/$label.stripped" 2>/dev/null || true
  emit "$label.executable_stripped_bytes" "$(stat -f %z "$out/$label.stripped")"
  emit "$label.archs" "$(lipo -archs "$exe" | tr ' ' ',')"
  rm -f "$out/$label.stripped"
}
[[ -n "$ios_app" ]] && measure_app ios "$ios_app"
[[ -n "$mac_app" ]] && measure_app mac "$mac_app"
echo "$out"
