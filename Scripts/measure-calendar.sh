#!/bin/zsh
# The calendar's open, week switch and scroll latency (P7-0, gates G3 and G4).
#
#   Scripts/measure-calendar.sh mac <seeded Plainpost.app> [output root] [runs]
#   sim-lock Scripts/measure-calendar.sh ios [output root] [runs]
#   Scripts/measure-calendar.sh --dry-run mac|ios ...   # print what would run, run nothing
#   Scripts/measure-calendar.sh --help
#
# mac: the seeded Debug bundle (com.marynavdovenko.Plainpost.debug-seeded, as
#   Scripts/run-mac-seeded-store.sh leaves it; it runs over its own temporary seeded store and the
#   in-process seeded calendar Node). Each run launches it, drives it through Accessibility
#   (Scripts/measure-calendar.swift: open to the first painted week, week switch, month walk,
#   week-grid scroll), records the settled footprint, and quits only the process it launched.
#   Needs Accessibility permission for the terminal.
# ios: Apps/PlainpostiOS's CalendarTimingUITests on the simulator (PLAINPOST_IOS_SIMULATOR_ID,
#   default the shared D17101C9 for timing): open to the first painted event, week switch, month
#   walk, day-grid scroll. Wrap it in sim-lock. DERIVED_DATA (default <output>/DerivedData) is kept
#   between runs; the first run builds.
#
# Knobs: WEEK_STEPS (default 8), SCROLL_STEPS (mac, default 20).
# Writes <output root>/calendar-<mode>-<timestamp>/run-<n>.txt and summary.txt (each key's median
# over the runs), and prints the directory.
set -euo pipefail
script="${0:A}"
zmodload zsh/datetime

usage() { sed -n '2,21p' "$script" | sed 's/^# \{0,1\}//'; }
dry=0
[[ "${1:-}" == "--help" || "${1:-}" == "-h" ]] && { usage; exit 0; }
[[ "${1:-}" == "--dry-run" ]] && { dry=1; shift; }
mode="${1:-}"
[[ "$mode" == "mac" || "$mode" == "ios" ]] || { usage >&2; exit 2; }
shift
root="${0:A:h:h}"
week_steps="${WEEK_STEPS:-8}"
scroll_steps="${SCROLL_STEPS:-20}"

summarize() {
  awk -F= '
    { values[$1] = values[$1] " " $2; if (!($1 in order)) { order[$1] = ++n; keys[n] = $1 } }
    END {
      for (i = 1; i <= n; i++) {
        count = split(values[keys[i]], list, " ")
        for (a = 1; a <= count; a++) for (b = a + 1; b <= count; b++) if (list[b] + 0 < list[a] + 0) { t = list[a]; list[a] = list[b]; list[b] = t }
        m = count % 2 ? list[(count + 1) / 2] : (list[count / 2] + list[count / 2 + 1]) / 2
        print keys[i] "=" m
      }
    }
  ' "$1"/run-*.txt > "$1/summary.txt"
}

if [[ "$mode" == "mac" ]]; then
  APP_PATH="${1:?usage: measure-calendar.sh mac <seeded Plainpost.app> [output root] [runs]}"
  APP_PATH="${APP_PATH:A}"
  OUTPUT_ROOT="${2:-$PWD/output}"
  RUNS="${3:-3}"
  EXECUTABLE="$APP_PATH/Contents/MacOS/Plainpost"
  OUTPUT_DIR="$OUTPUT_ROOT/calendar-mac-$(date +%Y%m%d-%H%M%S)"
  PROBE="$OUTPUT_DIR/measure-calendar"
  if (( dry )); then
    print "swiftc -O $root/Scripts/measure-calendar.swift -o $PROBE"
    print "$RUNS x: PLAINPOST_SEEDED_STORE=1 $EXECUTABLE & ; $PROBE <pid> <epoch> $week_steps $scroll_steps; footprint after settle"
    exit 0
  fi
  [[ -x "$EXECUTABLE" ]] || { print -u2 "Plainpost executable is missing: $EXECUTABLE"; exit 2; }
  bundle_id="$(/usr/libexec/PlistBuddy -c 'Print :CFBundleIdentifier' "$APP_PATH/Contents/Info.plist")"
  [[ "$bundle_id" == "com.marynavdovenko.Plainpost.debug-seeded" ]] || {
    print -u2 "Not a seeded bundle ($bundle_id): rename it as Scripts/run-mac-seeded-store.sh does."; exit 2; }
  mkdir -p "$OUTPUT_DIR"
  swiftc -O "$root/Scripts/measure-calendar.swift" -o "$PROBE"
  pid=''
  cleanup() { [[ -n "$pid" ]] && kill "$pid" 2>/dev/null || true; }
  trap cleanup EXIT
  for run in $(seq 1 "$RUNS"); do
    PLAINPOST_SEEDED_STORE=1 "$EXECUTABLE" >"$OUTPUT_DIR/app-$run.log" 2>&1 &
    pid="$!"
    process_epoch="$EPOCHREALTIME"
    if ! "$PROBE" "$pid" "$process_epoch" "$week_steps" "$scroll_steps" > "$OUTPUT_DIR/run-$run.txt"; then
      print -u2 "Run $run failed (see $OUTPUT_DIR/run-$run.txt)."; exit 4
    fi
    sleep 3 # settle, then the footprint the calendar left
    footprint_kib="$(footprint "$pid" 2>/dev/null | awk '/phys_footprint:/ { v=$2; u=$3; if (u ~ /^M/) v *= 1024; else if (u ~ /^G/) v *= 1048576; print int(v); exit }')"
    print "settled_footprint_kib=${footprint_kib:-0}" >> "$OUTPUT_DIR/run-$run.txt"
    print "settled_rss_kib=$(ps -p "$pid" -o rss= | tr -d ' ')" >> "$OUTPUT_DIR/run-$run.txt"
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
    pid=''
    sleep 1
  done
else
  OUTPUT_ROOT="${1:-$PWD/output}"
  RUNS="${2:-3}"
  sim="${PLAINPOST_IOS_SIMULATOR_ID:-D17101C9-01EB-488D-AFE1-58E6C089B853}"
  OUTPUT_DIR="$OUTPUT_ROOT/calendar-ios-$(date +%Y%m%d-%H%M%S)"
  derived="${DERIVED_DATA:-$OUTPUT_ROOT/DerivedData}"
  cmd=(xcodebuild test -project "$root/Apps/PlainpostiOS/Plainpost.xcodeproj" -scheme Plainpost -configuration Debug
    -destination "platform=iOS Simulator,id=$sim" -derivedDataPath "$derived"
    -only-testing:PlainpostUITests/CalendarTimingUITests/testCalendarTimings)
  if (( dry )); then
    print "$RUNS x: TEST_RUNNER_PLAINPOST_CALENDAR_TIMING=1 TEST_RUNNER_PLAINPOST_CALENDAR_TIMING_STEPS=$week_steps ${cmd[*]}"
    exit 0
  fi
  mkdir -p "$OUTPUT_DIR"
  "$root/Scripts/build-core.sh" >/dev/null
  for run in $(seq 1 "$RUNS"); do
    if ! TEST_RUNNER_PLAINPOST_CALENDAR_TIMING=1 TEST_RUNNER_PLAINPOST_CALENDAR_TIMING_STEPS="$week_steps" \
      "${cmd[@]}" > "$OUTPUT_DIR/xcodebuild-$run.log" 2>&1; then
      print -u2 "Run $run failed (see $OUTPUT_DIR/xcodebuild-$run.log)."; exit 4
    fi
    sed -n 's/.*CALENDAR_TIMING ios\.\([a-z0-9_]*=[0-9.]*\).*/\1/p' "$OUTPUT_DIR/xcodebuild-$run.log" > "$OUTPUT_DIR/run-$run.txt"
    [[ -s "$OUTPUT_DIR/run-$run.txt" ]] || { print -u2 "Run $run printed no timings (skipped?)."; exit 4; }
  done
fi
summarize "$OUTPUT_DIR"
print "$OUTPUT_DIR"
