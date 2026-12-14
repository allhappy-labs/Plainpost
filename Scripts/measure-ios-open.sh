#!/usr/bin/env bash
# Measures how fast the iPhone app opens, on the shared simulator, with the in-app fixture
# Sync Node standing in for a real one (DEBUG build; see DebugTwoAccountNodeSender).
#
#   Scripts/measure-ios-open.sh seed            # first launch: mirrors the fixture mailbox
#   Scripts/measure-ios-open.sh launch [runs]   # relaunch: time to the cached list
#   Scripts/measure-ios-open.sh tap-cold [runs] # push tap launches the app, mail not yet mirrored
#   Scripts/measure-ios-open.sh tap-resume [runs] # push tap while the app is in the background
#   Scripts/measure-ios-open.sh interactions [runs] # the §7.1 interaction budgets (#36), after `seed`
#
# interactions: the app runs with PLAINPOST_PERF_INTERACTIONS=1 over the seeded fixture mailbox, so its own driver
# (InteractionBudgetProbe, shared with the Mac) archives and undoes, opens, loads more, scrolls and searches. Each
# run's `interaction` log lines go to $OUT/interactions-<n>.log and Scripts/lib/interaction_budgets.py prints each
# budget against the owner's numbers. Scripts/measure-interaction-budgets.sh builds the Release app and runs this.
#
# Knobs (environment): LATENCY_MS (each Node request, default 150), BULK (grace's mailbox
# size, default 1500), DB (database name kept between runs, default "measure"), FRESH=1 (seed: the
# kept database is removed first, so the seed mirrors the fixture mailbox from nothing), WAIT
# (seconds per run, default 20), APP (the built Plainpost.app; default: this checkout's Debug
# simulator build).
# Times are read from the app's own log lines (categories `launch` and `notification-open`).
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
sim="${PLAINPOST_IOS_SIMULATOR_ID:-D17101C9-01EB-488D-AFE1-58E6C089B853}"
bundle="com.marynavdovenko.Plainpost.iOS"
scenario="${1:?scenario: seed | launch | tap-cold | tap-resume | interactions}"
runs="${2:-3}"
latency="${LATENCY_MS:-150}"
bulk="${BULK:-1500}"
db="${DB:-measure}"
wait_s="${WAIT:-20}"
out="${OUT:-/tmp/plainpost-measure}"
mkdir -p "$out"

# The Go mail core the app links (Spec A, A8); a no-op when current.
"$root/Scripts/build-core.sh" >/dev/null
if [[ -z "${APP:-}" ]]; then
  products="$(xcodebuild -project "$root/Apps/PlainpostiOS/Plainpost.xcodeproj" -scheme Plainpost -configuration Debug \
    -sdk iphonesimulator -showBuildSettings 2>/dev/null | awk -F' = ' '/ BUILT_PRODUCTS_DIR /{print $2; exit}')"
  APP="$products/Plainpost.app"
fi
[[ -d "$APP" ]] || { echo "no app at $APP; build the Plainpost scheme for the simulator first" >&2; exit 1; }
xcrun simctl install "$sim" "$APP"

child_env() {
  # simctl passes SIMCTL_CHILD_<name> to the launched app as <name>.
  export SIMCTL_CHILD_PLAINPOST_PERF_NODE="$db"
  export SIMCTL_CHILD_PLAINPOST_DEBUG_NODE_LATENCY_MS="$latency"
  export SIMCTL_CHILD_PLAINPOST_DEBUG_NODE_BULK_MESSAGES="$bulk"
  unset SIMCTL_CHILD_PLAINPOST_DEBUG_NODE_LATE_MESSAGE SIMCTL_CHILD_PLAINPOST_PERF_TAP_NODE_MESSAGE SIMCTL_CHILD_PLAINPOST_PERF_TAP_ON
  unset SIMCTL_CHILD_PLAINPOST_PERF_INTERACTIONS
}

# One run of the interaction driver: its `interaction` lines until it says it's done.
run_interactions() {
  local log="$out/interactions-$1.log" deadline=$((SECONDS + ${BUDGET_TIMEOUT:-600}))
  export SIMCTL_CHILD_PLAINPOST_PERF_INTERACTIONS=1
  for knob in PLAINPOST_PERF_ROUNDS PLAINPOST_PERF_LOAD_MORE_PAGES PLAINPOST_PERF_SCROLL_STEPS PLAINPOST_PERF_SEARCH_QUERIES; do
    [[ -n "${!knob:-}" ]] && export "SIMCTL_CHILD_$knob=${!knob}"
  done
  xcrun simctl spawn "$sim" log stream --style compact --level info \
    --predicate 'subsystem == "com.plainpost.performance" AND category == "interaction"' > "$log" 2>/dev/null &
  log_pid=$!
  sleep 1
  xcrun simctl launch --terminate-running-process "$sim" "$bundle" >/dev/null
  until grep -q 'interaction_probe \(done\|failed\)' "$log" 2>/dev/null; do
    if (( SECONDS > deadline )); then stop_log; echo "run $1: the driver never finished (see $log)" >&2; exit 4; fi
    sleep 1
  done
  grep -o 'interaction_probe failed.*' "$log" >&2 || true
  stop_log
  xcrun simctl terminate "$sim" "$bundle" 2>/dev/null || true
}

start_log() {
  xcrun simctl spawn "$sim" log stream --level debug --style compact \
    --predicate 'subsystem == "com.marynavdovenko.Plainpost"' > "$1" 2>/dev/null &
  log_pid=$!
  sleep 1
}

stop_log() { kill "$log_pid" 2>/dev/null || true; wait "$log_pid" 2>/dev/null || true; }

report() {
  python3 -I - "$1" "$2" ${REQUESTS:+requests} <<'PY'
import re, sys
from datetime import datetime
path, origin = sys.argv[1], sys.argv[2]
events = []
for line in open(path, errors="replace"):
    m = re.match(r"(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d+)\s+\S+\s+Plainpost\[[^\]]*\]\s+\[[^:\]]+:([^\]]+)\]\s+(.*)", line)
    if m:
        events.append((datetime.strptime(m.group(1)[:26], "%Y-%m-%d %H:%M:%S.%f"), m.group(2), m.group(3).strip()))
start = next((t for t, _, msg in events if msg.startswith(origin)), None)
if start is None:
    print(f"  no '{origin}' line"); sys.exit(0)
keys = ("app_init", "mail_root_prepare", "mail_session_made", "mail_shell_appeared", "runtime_built", "mail_list_first_rows", "notification_", "reader_",
        "node_mirror_pass", "node_mail_wake", "session_state") + (("node_request",) if len(sys.argv) > 3 else ())
seen = {}
for t, cat, msg in events:
    if t < start or not msg.startswith(keys): continue
    name = msg.split(" ")[0]
    seen[name] = seen.get(name, 0) + 1
    if seen[name] > 4 and name != "node_request": continue
    print(f"  {(t - start).total_seconds() * 1000:8.0f} ms  {msg[:150]}")
PY
}

run_once() {
  local label="$1" log="$out/$1.log"
  start_log "$log"
  case "$scenario" in
    tap-resume)
      xcrun simctl launch --terminate-running-process "$sim" "$bundle" >/dev/null
      sleep "$wait_s"
      xcrun simctl launch "$sim" com.apple.Preferences >/dev/null
      sleep "${BACKGROUND_S:-10}"
      xcrun simctl launch "$sim" "$bundle" >/dev/null
      ;;
    *)
      xcrun simctl launch --terminate-running-process "$sim" "$bundle" >/dev/null
      ;;
  esac
  sleep "$wait_s"
  stop_log
  echo "== $label"
  case "$scenario" in
    tap-*) report "$log" notification_tapped ;;
    *) report "$log" app_init ;;
  esac
}

child_env
case "$scenario" in
  seed)
    wait_s="${WAIT:-60}"
    # A kept database can go stale (its account's mail source changed) and then never mirrors again.
    [[ "${FRESH:-0}" == 1 ]] && export SIMCTL_CHILD_PLAINPOST_PERF_NODE_FRESH=1
    run_once seed
    unset SIMCTL_CHILD_PLAINPOST_PERF_NODE_FRESH
    ;;
  launch)
    for i in $(seq 1 "$runs"); do run_once "launch-$i"; done
    ;;
  interactions)
    rm -f "$out"/interactions-*.log
    for i in $(seq 1 "$runs"); do run_interactions "$i"; done
    python3 -I "$root/Scripts/lib/interaction_budgets.py" --platform "iPhone simulator $sim" \
      --summary "$out/interactions-budgets.txt" "$out"/interactions-*.log
    ;;
  tap-cold|tap-resume)
    for i in $(seq 1 "$runs"); do
      late="late.$(uuidgen | tr 'A-Z' 'a-z' | cut -c1-8)"
      export SIMCTL_CHILD_PLAINPOST_DEBUG_NODE_LATE_MESSAGE="$late"
      export SIMCTL_CHILD_PLAINPOST_PERF_TAP_NODE_MESSAGE="$late"
      export SIMCTL_CHILD_PLAINPOST_PERF_TAP_ON="${scenario#tap-}"
      [[ "$scenario" == "tap-cold" ]] && export SIMCTL_CHILD_PLAINPOST_PERF_TAP_ON=launch
      run_once "$scenario-$i"
    done
    ;;
  *) echo "unknown scenario $scenario" >&2; exit 2 ;;
esac
xcrun simctl terminate "$sim" "$bundle" 2>/dev/null || true
