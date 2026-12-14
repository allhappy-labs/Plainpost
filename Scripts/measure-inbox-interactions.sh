#!/bin/zsh
# The Mac mailbox's list, open and scroll latency on the seeded Debug app (spec A9: list, open and
# scroll through the reader core), beside Scripts/measure-inbox-performance.sh's launch, window and
# memory numbers (that script and its outputs are unchanged).
#
#   Scripts/measure-inbox-interactions.sh <seeded Plainpost.app> [output root] [runs]
#   Scripts/measure-inbox-interactions.sh --budgets <seeded Plainpost.app> [output root] [runs]
#
# --budgets: the client-runtime design's §7.1 interaction budgets (#36) instead of the Accessibility probe. The app
# runs with PLAINPOST_PERF_INTERACTIONS=1, so its own driver (InteractionBudgetProbe) archives and undoes, opens,
# loads more, scrolls and searches; each run's `interaction` log lines go to budgets-<n>.log and
# Scripts/lib/interaction_budgets.py prints each budget against the owner's numbers (budgets.txt). No Accessibility
# permission needed. Scripts/measure-interaction-budgets.sh builds the Release app and runs this.
#
# The app must be a seeded Debug bundle (bundle identifier com.marynavdovenko.Plainpost.debug-seeded,
# ad-hoc signed, as Scripts/run-mac-seeded-store.sh leaves it): renamed, it always runs over its own
# temporary seeded store and home, never the installed app's. Each run launches it with
# PLAINPOST_SEEDED_BULK (default 600) more messages, so the list has something to scroll, drives it
# through Accessibility (Scripts/measure-inbox-interactions.swift: list, 5 opens and backs, 40 scroll
# steps), and quits only the process it launched. Needs Accessibility permission for the terminal.
#
# Writes <output root>/inbox-interactions-<timestamp>/run-<n>.txt and summary.txt (each key's median
# over the runs), and prints the directory.
set -euo pipefail
zmodload zsh/datetime

root="${0:A:h:h}"
BUDGETS=0
if [[ "${1:-}" == "--budgets" ]]; then BUDGETS=1; shift; fi
APP_PATH="${1:?usage: measure-inbox-interactions.sh [--budgets] <seeded Plainpost.app> [output root] [runs]}"
APP_PATH="${APP_PATH:A}"
OUTPUT_ROOT="${2:-$PWD/output}"
RUNS="${3:-3}"
BULK="${PLAINPOST_SEEDED_BULK:-600}"
EXECUTABLE="$APP_PATH/Contents/MacOS/Plainpost"
OUTPUT_DIR="$OUTPUT_ROOT/inbox-interactions-$(date +%Y%m%d-%H%M%S)"
PROBE="$OUTPUT_DIR/measure-inbox-interactions"

[[ -x "$EXECUTABLE" ]] || { print -u2 "Plainpost executable is missing: $EXECUTABLE"; exit 2; }
bundle_id="$(/usr/libexec/PlistBuddy -c 'Print :CFBundleIdentifier' "$APP_PATH/Contents/Info.plist")"
if [[ "$bundle_id" != "com.marynavdovenko.Plainpost.debug-seeded" ]]; then
  print -u2 "Not a seeded bundle ($bundle_id): rename it as Scripts/run-mac-seeded-store.sh does."
  exit 2
fi
mkdir -p "$OUTPUT_DIR"

pid=''
log_pid=''
cleanup() {
  [[ -n "$pid" ]] && kill "$pid" 2>/dev/null || true
  [[ -n "$log_pid" ]] && kill "$log_pid" 2>/dev/null || true
}
trap cleanup EXIT

if (( BUDGETS )); then
  OUTPUT_DIR="${OUTPUT_DIR/inbox-interactions-/interaction-budgets-}"
  mkdir -p "$OUTPUT_DIR"
  for run in $(seq 1 "$RUNS"); do
    log="$OUTPUT_DIR/budgets-$run.log"
    PLAINPOST_SEEDED_STORE=1 PLAINPOST_SEEDED_BULK="$BULK" PLAINPOST_PERF_INTERACTIONS=1 \
      "$EXECUTABLE" >"$OUTPUT_DIR/app-$run.log" 2>&1 &
    pid="$!"
    # The driver waits for the list and 4 s more before its first interaction: the stream is up by then.
    /usr/bin/log stream --style compact --level info --process "$pid" \
      --predicate 'subsystem == "com.plainpost.performance" AND category == "interaction"' >"$log" 2>/dev/null &
    log_pid="$!"
    deadline=$(( EPOCHSECONDS + ${BUDGET_TIMEOUT:-600} ))
    until grep -q 'interaction_probe \(done\|failed\)' "$log" 2>/dev/null; do
      if (( EPOCHSECONDS > deadline )) || ! kill -0 "$pid" 2>/dev/null; then
        print -u2 "Run $run: the driver never finished (see $log and $OUTPUT_DIR/app-$run.log)."
        exit 4
      fi
      sleep 1
    done
    grep -q 'interaction_probe failed' "$log" && print -u2 "Run $run: $(grep -o 'interaction_probe failed.*' "$log")"
    kill "$log_pid" 2>/dev/null || true; wait "$log_pid" 2>/dev/null || true; log_pid=''
    kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; pid=''
    sleep 1
  done
  python3 -I "$root/Scripts/lib/interaction_budgets.py" --platform "Mac (load $(sysctl -n vm.loadavg))" \
    --summary "$OUTPUT_DIR/budgets.txt" "$OUTPUT_DIR"/budgets-*.log
  print "$OUTPUT_DIR"
  exit 0
fi

swiftc -O "$root/Scripts/measure-inbox-interactions.swift" -o "$PROBE"

for run in $(seq 1 "$RUNS"); do
  PLAINPOST_SEEDED_STORE=1 PLAINPOST_SEEDED_BULK="$BULK" "$EXECUTABLE" >"$OUTPUT_DIR/app-$run.log" 2>&1 &
  pid="$!"
  process_epoch="$EPOCHREALTIME"
  if ! "$PROBE" "$pid" "$process_epoch" > "$OUTPUT_DIR/run-$run.txt"; then
    print -u2 "Run $run failed (see $OUTPUT_DIR/run-$run.txt)."
    exit 4
  fi
  kill "$pid" 2>/dev/null || true
  wait "$pid" 2>/dev/null || true
  pid=''
  sleep 1
done

# Each key's median over the runs.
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
' "$OUTPUT_DIR"/run-*.txt > "$OUTPUT_DIR/summary.txt"
print "$OUTPUT_DIR"
