#!/usr/bin/env bash
# One gate for the shared Swift ↔ Go contracts (Spec E, E6: docs/plans/2026-11-07-shared-contracts-spec.md).
#
#   Scripts/test-contracts.sh [--skip-ios] [--skip-ajv] [--skip-cross-build] [--require-live] [--require-swift] [--verbose]
#       --skip-ios      leave out the iOS simulator step (it's the slowest)
#       --skip-ajv      leave out the existing AJV validators (they fetch ajv-cli through npx once)
#       --skip-cross-build  leave out the Android/Windows cross-build (step 9; it downloads zig once, so offline hosts skip it)
#       --require-live  a missing live Postgres fails instead of skipping (sets PLAINPOST_REQUIRE_LIVE_POSTGRES=1)
#       --require-swift a host without xcrun/swift (Linux) fails the Swift steps and the Xcode-only core-api-v1 checks
#                       instead of skipping them "SKIPPED (needs macOS)"; the Mac gate must pass it
#       --verbose       stream every step's output (otherwise it goes to a log, and a failing step prints its tail)
#
# Steps, each a no-op with "SKIPPED: <reason>" while its inputs don't exist yet:
#   1. codegen --check                  Scripts/protocol-codegen/codegen.py (Spec E, E3): generated code is current
#   2. node validators                   Protocol/validate-vectors.mjs, plus the existing AJV validators
#   3. python generators --check         the mail-mode and calendar contract-vector generators, and the case lists of
#                                        the Swift-captured families; then the mode-branch ratchet,
#                                        Scripts/check-mode-branches.sh: Swift's Direct/Node branches may not grow past
#                                        Scripts/check-mode-branches.baseline (core-account-registry design, §3);
#                                        and the Settings form-kit ratchet, Scripts/check-settings-form-kit.sh: a
#                                        Settings view may not gain bare controls past Scripts/check-settings-form-kit.baseline
#   4. go vectors + conformance          `go test -count=1 ./... -run '^TestVector'`, then the conformance packages; both
#                                        fail when a package with readers ran none or a listed package doesn't exist.
#                                        Then the same for Services/PlainpostHosted's readers (Central's model gateway)
#   5. go live Postgres                  `TestVectorLive…` readers against TEST_POSTGRES_URL
#   6. swift macOS                       Scripts/swift-test-isolated.sh --filter <the vector classes>
#   7. swift iOS                         Scripts/test-shared-ios.sh test on Plainpost Sim 2 (through its own sim-lock)
#   7b. iphone app tests build           Scripts/test-ios-app.sh build: the iPhone app and its PlainpostTests target compile
#                                        (build-for-testing, no simulator; `test-ios-app.sh test` runs them)
#      Steps 6 and 7 also fail when a VECTOR_TESTS class didn't run (a typo or a rename filters it out silently).
#   8. core-api-v1                       Spec A's C archive and ABI: Scripts/build-core.sh (stamp current, cgo's
#                                        export header against pp_core.h) and Scripts/test-build-core.sh (the stamp
#                                        agrees across invocation paths; the build lock) — both need Xcode, so a host
#                                        without xcrun skips them ("core-api-v1 archive"); then all of core/api,
#                                        core/ffi (panic, host timeout, crash file, Close racing every entry point)
#                                        and the boundary test with -count=1 -race ("core-api-v1 go tests", runs
#                                        everywhere). Its vector readers also run in steps 4, 6 and 7.
#   9. core cross-build                  Scripts/test-core-cross-build.sh (issue #33): the core's c-shared/c-archive and
#                                        packages with cgo for android/arm64 and windows/amd64, through a pinned zig. Runs
#                                        on macOS and Linux alike (needs network the first time, for zig; no sudo).
#   Steps 6, 7, 7b and the archive half of 8 need macOS (xcrun, swift): without them they print
#   "SKIPPED (needs macOS)" and the gate can still pass; --require-swift turns that into a failure.
# Every step runs even after a failure; the summary table lists each one, and the exit status is 1 if any failed.
#
# Environment: SIMULATOR_ID (default Plainpost Sim 2, AE6A6C2C-…; D17101C9 is kept for timing work),
# TEST_POSTGRES_URL (live step), CONTRACTS_LOG_DIR (default a fresh directory under $TMPDIR), STAGE and
# DERIVED_DATA (iOS step; default $TMPDIR/plainpost-contracts-ios-<checkout hash>/{src,dd}; the simulator can't read
# an external volume, so keep both on the internal disk). PLAINPOST_VECTOR_CAPTURE is unset: the gate compares, never
# captures.
set -euo pipefail

repo="$(cd -P "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo"

# The Swift vector readers, as Target/Class. This is the one list: the macOS step filters on all of them, and the
# iOS step runs those whose target isn't in MACOS_ONLY_TARGETS (docs/testing.md, "Contract vectors").
VECTOR_TESTS="
PlainpostCoreTests/ContractHarnessVectorTests
PlainpostCoreTests/MailRuleConformanceTests
PlainpostCoreTests/ProviderFixtureConformanceTests
PlainpostCoreTests/SnoozeVectorTests
PlainpostCoreTests/ScheduledMailVectorTests
PlainpostCoreTests/FoldersVectorTests
PlainpostCoreTests/MailAccountIDVectorTests
PlainpostAccountsTests/OAuthVectorTests
PlainpostAccountsTests/ProviderFailureVectorTests
PlainpostAccountsTests/ConsumerDomainVectorTests
PlainpostCoreNodeStoreTests/TransportSecurityVectorTests
PlainpostDBTests/UnreadVectorTests
PlainpostAccountProtocolTests/NotificationMailFilterConformanceTests
PlainpostAccountProtocolTests/TrustV2VectorTests
PlainpostAccountProtocolTests/AccountCodecTests
PlainpostAccountProtocolTests/SessionManifestCodecTests
PlainpostAccountProtocolTests/RootSetVectorTests
PlainpostAccountProtocolTests/ManifestRefreshVectorTests
PlainpostNodeTransportTests/NodeSyncVectorTests
PlainpostNodeTransportTests/NodeSyncReaderToleranceTests
PlainpostNodeTransportTests/NodeSyncMailModeCodecTests
PlainpostNodeTransportTests/NodeSyncPlatformCodecTests
PlainpostNodeTransportTests/NodeSessionVectorTests
PlainpostNodeTransportTests/NodeSessionClockSkewVectorTests
PlainpostNodeTransportTests/NodeHandshakeVectorTests
PlainpostNodeTransportTests/NodeSyncMutationV2VectorTests
PlainpostNodeTransportTests/ScheduledJobListingVectorTests
PlainpostNodeTransportTests/GeneratedSchemaConstantsTests
PlainpostAccountProtocolTests/GeneratedAccountSchemaConstantsTests
PlainpostProtocolTypesTests/CodegenSelftestVectorTests
PlainpostProtocolTypesTests/CoreAPIV1VectorTests
PlainpostCoreBridgeTests/CoreAPICallVectorTests
PlainpostCoreBridgeTests/MailRuleBridgeVectorTests
PlainpostOperationsTests/MailRuleRoutingVectorTests
PlainpostCoreBridgeTests/AutoconfigVectorTests
PlainpostNodeTransportTests/OAuthNodeVectorTests
PlainpostDBTests/CoreReminderDateVectorTests
PlainpostCoreTests/SmartInboxRulesVectorTests
PlainpostCoreBridgeTests/CoreSmartInboxRulesVectorTests
PlainpostCoreBridgeTests/CoreNodeCalendarWireVectorTests
PlainpostCoreBridgeTests/CoreCalendarServiceTests
PlainpostDBTests/CoreSplitAssignmentVectorTests
PlainpostCoreTests/BodyTextVectorTests
PlainpostCoreTests/DraftRenderVectorTests
PlainpostCoreTests/SendRequestVectorTests
PlainpostDBTests/MessageIdentityVectorTests
PlainpostDBTests/CoreSearchQueryVectorTests
PlainpostDBTests/CoreSearchResultsVectorTests
PlainpostIntegrationTests/ProviderFixtureConformanceTests
PlainpostAccountProtocolTests/RichNotificationEnvelopeTests
PlainpostAccountProtocolTests/TypedNotificationTests
PlainpostAccountRuntimeTests/NodeAccountVectorTests
PlainpostAccountRuntimeTests/CentralLinkVectorTests
PlainpostAccountProtocolTests/CentralLinkTransportVectorTests
PlainpostAccountRuntimeTests/NodeSessionTransportTests
PlainpostCoreBridgeTests/CalendarDraftVectorTests
PlainpostCoreBridgeTests/CalendarTimeVectorTests
PlainpostCoreBridgeTests/MailActionsBridgeVectorTests
PlainpostCoreBridgeTests/FeatureAvailabilityBridgeVectorTests
PlainpostAITests/ModelGatewayVectorTests
PlainpostUITests/HostedSessionWireVectorTests
PlainpostUITests/HostedSignInNextStepVectorTests
PlainpostCLITests/CoreAgentRequestVectorTests
"
# Targets that don't build for iOS: PlainpostIntegrationTests depends on the Mac service and CLI, and PlainpostCLITests
# on the CLI (Mac only; its agent request signer's reader, agent-actions slice 7);
# PlainpostAccountRuntimeTests doesn't compile for iOS (AccountOperationFenceTests.swift uses Process, checked
# 2026-11-07), so its readers (node account, Central link, session transport vectors) run on macOS only until that
# test is guarded. (PlainpostNodeMailModeTests had the Node mirror's message-identity-v1 reader until P6-f deleted it
# with the Swift mirror; it has no vector reader left.)
MACOS_ONLY_TARGETS="PlainpostIntegrationTests PlainpostAccountRuntimeTests PlainpostCLITests"
# The Go packages whose existing readers pin shared fixtures (the mail core's policy: rules, notification filter,
# unread, folders, snooze and schedule; the provider corpus and transcripts; the Node's rule hook tenant gates,
# node-sync and calendar wire and domain, account trust, session auth and its HTTP transport, notification envelopes,
# Central link wire, trust and erase authorisation), plus protocol/account's check of its vocabulary against the
# generated account-v1 constants. Each entry must match a package (go_conformance_with_ran_check), so a moved package
# can't drop out silently. internal/node/postgres isn't listed: with TEST_POSTGRES_URL set it runs the whole live
# suite; its readers are TestVectorLive… (step 5).
GO_CONFORMANCE_PACKAGES="./core/policy/... ./core/provider/... ./internal/node/rules
./internal/node/clientapi/... ./internal/node/accounttrust/... ./protocol/account ./internal/node/sessionauth ./protocol/nodesession
./internal/node/httpserver ./internal/node/notification ./protocol/notification ./protocol/linkwire ./protocol/trust
./protocol/eraseauth ./core/calendar/... ./internal/node/enrollment ./internal/node/scheduledmail ./core/engine/jobs"
SIMULATOR_ID="${SIMULATOR_ID:-AE6A6C2C-1B0C-4C01-A579-E84267166897}"

skip_ios=0 skip_ajv=0 skip_cross_build=0 require_live=0 require_swift=0 verbose=0
for argument in "$@"; do
  case "$argument" in
    --skip-ios) skip_ios=1 ;;
    --skip-ajv) skip_ajv=1 ;;
    --skip-cross-build) skip_cross_build=1 ;;
    --require-live) require_live=1 ;;
    --require-swift) require_swift=1 ;;
    --verbose) verbose=1 ;;
    -h|--help) awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"; exit 0 ;;
    *) echo "unknown option: $argument (see --help)" >&2; exit 2 ;;
  esac
done
if [ "$require_live" = 1 ]; then export PLAINPOST_REQUIRE_LIVE_POSTGRES=1; fi
# Capture mode makes the Swift-captured readers write expect instead of comparing it (they fail in that mode too).
for capture in PLAINPOST_VECTOR_CAPTURE TEST_RUNNER_PLAINPOST_VECTOR_CAPTURE; do
  if [ -n "${!capture+set}" ]; then
    echo "note: unsetting $capture; the gate compares vectors, it never captures them" >&2
    unset "$capture"
  fi
done

logs="${CONTRACTS_LOG_DIR:-$(mktemp -d "${TMPDIR:-/tmp}/plainpost-contracts.XXXXXX")}"
mkdir -p "$logs"
summary_names=() summary_results=() summary_seconds=()
failed=0
started=$SECONDS

record() { summary_names+=("$1"); summary_results+=("$2"); summary_seconds+=("$3"); }

skip() { # skip <step> <reason>; a reason starting "(needs macOS)" prints as "SKIPPED (needs macOS): …"
  local label="SKIPPED: $2"
  case "$2" in "(needs macOS) "*) label="SKIPPED (needs macOS): ${2#"(needs macOS) "}" ;; esac
  echo "==> $1"
  echo "$label"
  record "$1" "$label" 0
}

# The Swift steps and the Xcode-only archive checks need macOS. Without xcrun and swift they are skipped by name, or
# fail under --require-swift.
if command -v xcrun >/dev/null 2>&1 && command -v swift >/dev/null 2>&1; then have_xcode=1; else have_xcode=0; fi

# shellcheck disable=SC2329 # invoked through run
needs_macos_failure() { echo "$1 needs macOS (xcrun and swift are not on PATH) and --require-swift was given" >&2; return 1; }

# needs_macos <step> <command…>: runs the step on a host with Xcode; elsewhere skips it, or fails under --require-swift.
needs_macos() {
  local name="$1"; shift
  if [ "$have_xcode" = 1 ]; then
    run "$name" "$@"
  elif [ "$require_swift" = 1 ]; then
    run "$name" needs_macos_failure "$name"
  else
    skip "$name" "(needs macOS) xcrun/swift not found; pass --require-swift to fail instead"
  fi
}

run() { # run <step> <command…>
  local name="$1"; shift
  local log start=$SECONDS status=0
  log="$logs/$(printf '%02d' "${#summary_names[@]}")-$(echo "$name" | tr -c 'A-Za-z0-9\n' '-').log"
  echo "==> $name"
  if [ "$verbose" = 1 ]; then
    "$@" 2>&1 | tee "$log" || status=${PIPESTATUS[0]}
  else
    "$@" >"$log" 2>&1 || status=$?
  fi
  local seconds=$((SECONDS - start))
  if [ "$status" = 0 ]; then
    echo "PASS (${seconds}s)"
    record "$name" PASS "$seconds"
  else
    [ "$verbose" = 1 ] || tail -n 60 "$log"
    echo "FAIL (exit $status, ${seconds}s; log: $log)"
    record "$name" "FAIL (exit $status)" "$seconds"
    failed=1
  fi
}

# shellcheck disable=SC2329 # invoked through run
# Runs both AJV validators at once (each spends most of its ~20–40 s starting npx).
ajv_validators() {
  local schema_bytes_log="$logs/ajv-schema-bytes.log" acceptance_log="$logs/ajv-session-acceptance.log"
  node Protocol/node-sync-v1/validate-schema-bytes.cjs >"$schema_bytes_log" 2>&1 & local schema_bytes=$!
  node Protocol/node-session-v1/validate-acceptance.mjs >"$acceptance_log" 2>&1 & local acceptance=$!
  local status=0
  wait "$schema_bytes" || { status=1; echo "node-sync-v1/validate-schema-bytes.cjs failed:"; tail -n 40 "$schema_bytes_log"; }
  wait "$acceptance" || { status=1; echo "node-session-v1/validate-acceptance.mjs failed:"; tail -n 40 "$acceptance_log"; }
  [ "$status" = 0 ] && cat "$schema_bytes_log" "$acceptance_log"
  return "$status"
}

# go test stops a package at 10 minutes unless told otherwise; core/store/sqlite alone ran 9 on an idle machine and hit
# the limit under load (#111). Every Go step here passes one limit: GO_TEST_TIMEOUT, else the -timeout of GOFLAGS (the
# way a run of Scripts/test-go-core.sh raises it), else 30 minutes. The two scripts agree.
go_test_timeout="${GO_TEST_TIMEOUT:-30m}"
[[ "${GOFLAGS:-}" =~ -timeout=([^[:space:]]+) ]] && go_test_timeout="${BASH_REMATCH[1]}"

# shellcheck disable=SC2329 # invoked through run
go_in_module() { (cd Services/PlainpostGo && "$@"); }
# shellcheck disable=SC2329 # invoked through go_hosted_vectors_with_ran_check
go_in_hosted() { (cd Services/PlainpostHosted && "$@"); }

swift_filter() { # ^(Target\.Class|…)/
  local entries=() entry
  for entry in $VECTOR_TESTS; do entries+=("${entry%%/*}\\.${entry#*/}"); done
  local IFS='|'
  echo "^(${entries[*]})/"
}

ios_targets() {
  local targets="" entry target
  for entry in $(ios_entries); do
    target="${entry%%/*}"
    case " $targets " in *" $target "*) ;; *) targets="${targets:+$targets }$target" ;; esac
  done
  echo "$targets"
}

# shellcheck disable=SC2329 # invoked through run
# Runs a Swift test command, then fails if any of the given Target/Class entries has no test case in its output: a
# typo'd or renamed class matches nothing and would otherwise pass silently.
swift_with_ran_check() { # swift_with_ran_check "<Target/Class …>" <command…>
  local expected="$1"; shift
  local output="$logs/swift-ran-check.$$.$RANDOM.log" status=0 entry missing=()
  "$@" 2>&1 | tee "$output" || status=${PIPESTATUS[0]}
  for entry in $expected; do
    # XCTest on macOS (swift test) and the simulator (xcodebuild) both print "Test Case '-[Target.Class test…]'".
    grep -qF "Test Case '-[${entry%%/*}.${entry#*/} " "$output" || missing+=("$entry")
  done
  rm -f "$output"
  if [ "${#missing[@]}" -gt 0 ]; then
    echo "FAIL: ${#missing[@]} VECTOR_TESTS class(es) ran no test case (misspelled, renamed or removed?): ${missing[*]}"
    [ "$status" = 0 ] && status=1
  fi
  return "$status"
}

# shellcheck disable=SC2329 # invoked through run
# Runs the Go TestVector readers, then fails if a package that has one ran none ("[no tests to run]", or no result
# line at all): a reader renamed out of the ^TestVector pattern, or a package the run skipped.
go_vectors_with_ran_check() {
  local output="$logs/go-ran-check.$$.$RANDOM.log" status=0 module dir missing=()
  module="$(go_in_module go list -m)"
  # The archive's tags: core/ffi's readers open a writer core, which opens core-mail.sqlite on the platform SQLite.
  go_in_module go test -count=1 -timeout "$go_test_timeout" -tags "libsqlite3 sqlite_omit_load_extension" ./... -run '^TestVector' 2>&1 | tee "$output" || status=${PIPESTATUS[0]}
  for dir in $(cd Services/PlainpostGo && { grep -rlE '^func TestVector' --include='*_test.go' . || true; } | sed 's|/[^/]*$||' | sort -u); do
    local package="$module${dir#.}"
    if ! grep -qE "^(ok|FAIL|---)[[:space:]]+${package}([[:space:]]|$)" "$output" ||
      grep -qE "^ok[[:space:]]+${package}[[:space:]].*\[no tests to run\]" "$output"; then
      missing+=("$package")
    fi
  done
  rm -f "$output"
  if [ "${#missing[@]}" -gt 0 ]; then
    echo "FAIL: ${#missing[@]} Go package(s) with TestVector readers ran none: ${missing[*]}"
    [ "$status" = 0 ] && status=1
  fi
  return "$status"
}

# shellcheck disable=SC2329 # invoked through run
# Services/PlainpostHosted's TestVector readers (Central: model-gateway-v1), with the same ran check.
go_hosted_vectors_with_ran_check() {
  local output="$logs/go-hosted-ran-check.$$.$RANDOM.log" status=0 module dir missing=()
  module="$(go_in_hosted go list -m)"
  go_in_hosted go test -count=1 -timeout "$go_test_timeout" ./... -run '^TestVector' 2>&1 | tee "$output" || status=${PIPESTATUS[0]}
  for dir in $(cd Services/PlainpostHosted && { grep -rlE '^func TestVector' --include='*_test.go' . || true; } | sed 's|/[^/]*$||' | sort -u); do
    local package="$module${dir#.}"
    if ! grep -qE "^(ok|FAIL|---)[[:space:]]+${package}([[:space:]]|$)" "$output" ||
      grep -qE "^ok[[:space:]]+${package}[[:space:]].*\[no tests to run\]" "$output"; then
      missing+=("$package")
    fi
  done
  rm -f "$output"
  if [ "${#missing[@]}" -gt 0 ]; then
    echo "FAIL: ${#missing[@]} hosted Go package(s) with TestVector readers ran none: ${missing[*]}"
    [ "$status" = 0 ] && status=1
  fi
  return "$status"
}

# shellcheck disable=SC2329 # invoked through run
# Runs the conformance packages, after checking that every entry of GO_CONFORMANCE_PACKAGES matches a package: go test
# only warns about a pattern that matches nothing (a moved package) and passes.
go_conformance_with_ran_check() {
  local pattern missing=()
  for pattern in $GO_CONFORMANCE_PACKAGES; do
    [ -n "$(go_in_module go list "$pattern" 2>/dev/null)" ] || missing+=("$pattern")
  done
  if [ "${#missing[@]}" -gt 0 ]; then
    echo "FAIL: ${#missing[@]} GO_CONFORMANCE_PACKAGES entr(y/ies) match no package (moved or removed?): ${missing[*]}"
    return 1
  fi
  # shellcheck disable=SC2086 # the package list is word-split on purpose
  go_in_module go test -count=1 -timeout "$go_test_timeout" -tags "libsqlite3 sqlite_omit_load_extension" $GO_CONFORMANCE_PACKAGES
}

ios_entries() {
  local entry
  for entry in $VECTOR_TESTS; do
    case " $MACOS_ONLY_TARGETS " in *" ${entry%%/*} "*) continue ;; esac
    echo "$entry"
  done
}

ios_only_testing() {
  local entry
  for entry in $(ios_entries); do echo "-only-testing:$entry"; done
}

# 1. Generated code (Sources/PlainpostProtocolTypes/Generated, Services/PlainpostGo/protocol/gen) is current.
run "codegen --check" python3 Scripts/protocol-codegen/codegen.py --check

# 2. Vector files and schemas.
run "node validate-vectors" node Protocol/validate-vectors.mjs
if [ "$skip_ajv" = 1 ]; then
  skip "node AJV validators" "--skip-ajv"
elif ! command -v npx >/dev/null 2>&1; then
  skip "node AJV validators" "npx is not installed"
else
  run "node AJV validators" ajv_validators
fi

# 3. Generated vectors are current.
for generator in Scripts/generate-mail-mode-contract-vectors.py Scripts/generate-calendar-contract-vectors.py \
  Scripts/generate-swift-captured-vectors.py; do
  if [ -f "$generator" ]; then
    run "python $(basename "$generator" .py) --check" python3 "$generator" --check
  else
    skip "python $(basename "$generator" .py) --check" "$generator doesn't exist"
  fi
done
# Swift grows no new Direct/Node mode branches: the core routes (core-account-registry design, §3; CLAUDE.md).
run "mode-branch ratchet" Scripts/check-mode-branches.sh
# Settings views gain no bare Button/TextField/Toggle/Picker rows: they use the form kit (docs/design/form-kit.md).
run "settings form-kit ratchet" Scripts/check-settings-form-kit.sh

# 4. Go readers. -count=1: go test's cache doesn't see edits to the fixtures under Protocol/ (checked 2026-11-07: a
# broken self-test.json still passed "(cached)"), so a cached run could pass a changed vector unread.
run "go TestVector*" go_vectors_with_ran_check
run "go conformance packages" go_conformance_with_ran_check
run "go hosted TestVector*" go_hosted_vectors_with_ran_check

# 5. Live Postgres readers: TestVectorLive… tests (the unread SQL check, Spec E, E2) against a real database.
live_packages="$(cd Services/PlainpostGo && { grep -rlE '^func TestVectorLive' --include='*_test.go' . || true; } | sed 's|/[^/]*$||' | sort -u | tr '\n' ' ')"
if [ -z "${TEST_POSTGRES_URL:-}" ]; then
  if [ "$require_live" = 1 ]; then
    run "go live Postgres" sh -c 'echo "TEST_POSTGRES_URL is required with --require-live" >&2; exit 1'
  else
    skip "go live Postgres" "live Postgres (TEST_POSTGRES_URL is not set)"
  fi
elif [ -z "$live_packages" ]; then
  skip "go live Postgres" "live Postgres (no TestVectorLive readers exist yet, Spec E, E-2)"
else
  # shellcheck disable=SC2086
  run "go live Postgres" go_in_module go test -count=1 -timeout "$go_test_timeout" $live_packages -run '^TestVectorLive'
fi

# 6. Swift readers on macOS.
needs_macos "swift macOS vectors" swift_with_ran_check "$VECTOR_TESTS" Scripts/swift-test-isolated.sh --filter "$(swift_filter)"

# 7. Swift readers on the iOS simulator. test-shared-ios.sh wraps xcodebuild in sim-lock itself.
if [ "$skip_ios" = 1 ]; then
  skip "swift iOS vectors" "--skip-ios"
else
  only_testing=()
  while IFS= read -r line; do only_testing+=("$line"); done < <(ios_only_testing)
  # A stage and DerivedData of this checkout's own (kept between runs, so a rerun rebuilds only what changed),
  # not test-shared-ios.sh's shared default, which another session's run could overwrite mid-build.
  ios_root="${TMPDIR:-/tmp}"
  ios_root="${ios_root%/}/plainpost-contracts-ios-$(printf '%s' "$repo" | cksum | cut -d' ' -f1)"
  needs_macos "swift iOS vectors" swift_with_ran_check "$(ios_entries)" env TARGETS="$(ios_targets)" SIMULATOR_ID="$SIMULATOR_ID" \
    STAGE="${STAGE:-$ios_root/src}" DERIVED_DATA="${DERIVED_DATA:-$ios_root/dd}" \
    Scripts/test-shared-ios.sh test "${only_testing[@]}"
fi

# 7b. The iPhone app's own unit-test target (Apps/PlainpostiOS, PlainpostTests) compiles. Build only: the shared
# tests above and the app's UI tests need the simulator, this one just keeps the target from rotting unnoticed.
if [ "$skip_ios" = 1 ]; then
  skip "iphone app tests build" "--skip-ios"
else
  needs_macos "iphone app tests build" Scripts/test-ios-app.sh build
fi

# 8. Spec A's core API: the C archive is current and its header matches the exports, and the ABI's and store's own tests
# (with the archive's build tags: the store links the system SQLite, like the apps).
# shellcheck disable=SC2329 # invoked through run
core_api_archive_checks() { Scripts/build-core.sh && Scripts/build-core.sh --check && Scripts/test-build-core.sh; }
# shellcheck disable=SC2329 # invoked through run
core_api_go_tests() {
  go_in_module go test -count=1 -race -timeout "$go_test_timeout" -tags "libsqlite3 sqlite_omit_load_extension" ./core/api/... ./core/ffi/... ./core/store/... ./internal/boundary/...
}
needs_macos "core-api-v1 archive" core_api_archive_checks
run "core-api-v1 go tests" core_api_go_tests

# 9. The core builds with cgo for the non-Apple shells (Android, Windows): Scripts/test-core-cross-build.sh.
if [ "$skip_cross_build" = 1 ]; then
  skip "core cross-build" "--skip-cross-build"
else
  run "core cross-build" Scripts/test-core-cross-build.sh
fi

echo
echo "Contract gate summary (logs: $logs)"
printf '%-44s %-72s %6s\n' STEP RESULT SECONDS
for index in "${!summary_names[@]}"; do
  printf '%-44s %-72s %6s\n' "${summary_names[$index]}" "${summary_results[$index]}" "${summary_seconds[$index]}"
done
printf '%-44s %-72s %6s\n' total "$([ "$failed" = 0 ] && echo PASS || echo FAIL)" "$((SECONDS - started))"
exit "$failed"
