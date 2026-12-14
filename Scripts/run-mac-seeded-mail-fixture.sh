#!/usr/bin/env bash
# The seeded Debug Mac app with its mail on the Go core, against a local mail server (P4-f2): the
# seeded store (Scripts/run-mac-seeded-store.sh) plus a "Fixture" Direct account whose IMAP and SMTP
# are plainpost-ios-mail-fixture's (providertest behind a control API, implicit TLS on loopback).
# The app opens its core as the writer, as PlainpostService does, and runs the fixture account's
# sync (IDLE on), inbox actions, drafts, sends and approvals through CoreMailEngine, exactly as the
# service maps them (CoreForegroundMail). See docs/testing.md.
#
#   Scripts/run-mac-seeded-mail-fixture.sh             build the app and the fixture, start both
#   Scripts/run-mac-seeded-mail-fixture.sh --no-build  start the last app build (the fixture is rebuilt if stale)
#   Scripts/run-mac-seeded-mail-fixture.sh --stop <work dir>
#                                                      shut the fixture down and quit the app this script started
#
# Both run in a fresh temporary work directory, printed with the PIDs, the fixture's control port and
# the app's store. <work dir>/fixture.env has the values as shell assignments (source it to drive the
# control API: curl "http://127.0.0.1:$PLAINPOST_MAIL_FIXTURE_CONTROL/state"). The bundle is renamed
# and ad-hoc signed as run-mac-seeded-store.sh does; the installed app, its service and data are never
# touched. PLAINPOST_SEEDED_DERIVED_DATA overrides the build directory.
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"

if [[ "${1:-}" == "--stop" ]]; then
    work="${2:?usage: run-mac-seeded-mail-fixture.sh --stop <work dir>}"
    # shellcheck disable=SC1091
    source "$work/fixture.env"
    curl -fsS --max-time 2 "http://127.0.0.1:$PLAINPOST_MAIL_FIXTURE_CONTROL/shutdown" >/dev/null 2>&1 || true
    for pid in "$PLAINPOST_SEEDED_APP_PID" "$PLAINPOST_MAIL_FIXTURE_PID"; do
        for _ in {1..20}; do kill -0 "$pid" 2>/dev/null || break; sleep 0.1; done
        kill "$pid" 2>/dev/null || true
    done
    echo "Stopped app $PLAINPOST_SEEDED_APP_PID and fixture $PLAINPOST_MAIL_FIXTURE_PID ($work kept)"
    exit 0
fi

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

work="$(mktemp -d "${TMPDIR:-/tmp}/plainpost-seeded-mail-fixture.XXXXXX")"
fixture="$work/plainpost-ios-mail-fixture"
(cd "$root/Services/PlainpostGo" && go build -trimpath -o "$fixture" ./cmd/plainpost-ios-mail-fixture) >"$work/fixture-build.log" 2>&1 || {
    echo "The fixture didn't build: $work/fixture-build.log" >&2; exit 1; }
"$fixture" "$work/readiness.json" >"$work/fixture.log" 2>&1 &
fixture_pid=$!
for _ in {1..100}; do
    [[ -s "$work/readiness.json" ]] && break
    kill -0 "$fixture_pid" 2>/dev/null || { echo "The fixture stopped: $work/fixture.log" >&2; exit 1; }
    sleep 0.1
done
[[ -s "$work/readiness.json" ]] || { echo "The fixture never got ready" >&2; kill "$fixture_pid"; exit 1; }
python3 - "$work/readiness.json" >"$work/fixture.env" <<'PY'
import json, shlex, sys
data = json.load(open(sys.argv[1]))
for env, field in [('PLAINPOST_MAIL_FIXTURE_CONTROL', 'controlPort'), ('PLAINPOST_MAIL_FIXTURE_IMAP_PORT', 'imapPort'),
                   ('PLAINPOST_MAIL_FIXTURE_SMTP_PORT', 'smtpPort'), ('PLAINPOST_MAIL_FIXTURE_IMAP_ANCHOR', 'anchor'),
                   ('PLAINPOST_MAIL_FIXTURE_SMTP_ANCHOR', 'smtpAnchor')]:
    print('export ' + env + '=' + shlex.quote(str(data[field])))
PY
echo "export PLAINPOST_MAIL_FIXTURE_PID=$fixture_pid" >>"$work/fixture.env"
# shellcheck disable=SC1091
source "$work/fixture.env"

/usr/libexec/PlistBuddy -c "Set :CFBundleIdentifier $bundle_id" "$plist"
/usr/libexec/PlistBuddy -c "Set :CFBundleName Plainpost Seeded" "$plist" 2>/dev/null \
    || /usr/libexec/PlistBuddy -c "Add :CFBundleName string Plainpost Seeded" "$plist"
codesign --force --sign - "$app" >/dev/null 2>&1

log="$work/app.log"
PLAINPOST_SEEDED_STORE=1 PLAINPOST_SEEDED_MAIL_FIXTURE=1 nohup "$app/Contents/MacOS/Plainpost" "$@" >"$log" 2>&1 &
app_pid=$!
echo "export PLAINPOST_SEEDED_APP_PID=$app_pid" >>"$work/fixture.env"
store=''
for _ in {1..100}; do
    store="$(sed -n 's/^Plainpost seeded store: //p' "$log" | tail -1)"
    [[ -n "$store" ]] && break
    kill -0 "$app_pid" 2>/dev/null || { echo "The app stopped: $log" >&2; exit 1; }
    sleep 0.1
done
echo "export PLAINPOST_SEEDED_STORE_PATH=$(printf %q "$store")" >>"$work/fixture.env"
echo "export PLAINPOST_SEEDED_CORE_PATH=$(printf %q "$(dirname "$store")/Core/core-mail.sqlite")" >>"$work/fixture.env"

echo "Plainpost Seeded (mail fixture): app pid $app_pid, fixture pid $fixture_pid"
echo "  control  http://127.0.0.1:$PLAINPOST_MAIL_FIXTURE_CONTROL/state"
echo "  store    ${store:-(not reported yet: see $log)}"
echo "  work dir $work (fixture.env, app.log, fixture.log)"
echo "  stop     $0 --stop $work"
