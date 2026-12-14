#!/usr/bin/env bash
# Runs the Node's Central link interop tests against the hosted module's
# test-only Central harness (Services/PlainpostHosted/cmd/plainpost-central-e2e).
# TEST_POSTGRES_URL and PLAINPOST_REQUIRE_LIVE_POSTGRES are inherited.
# PLAINPOST_INTEROP_GOFLAGS (e.g. -race) is appended to go test; the matrix
# sets it for its race pass.
set -euo pipefail

root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd -P)
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
die() { printf 'Central link interop: %s\n' "$*" >&2; exit 1; }

(cd "$root/Services/PlainpostHosted" && go build -o "$dir/plainpost-central-e2e" ./cmd/plainpost-central-e2e)

tests=(LiveCentralLinkEndToEnd LiveCentralLinkEraseDeletesTheLink LiveCentralLinkAgainstAnOlderCentral CentralAndNodeAgreeOnRelayRefusals)
status=0
(cd "$root/Services/PlainpostGo" &&
	PLAINPOST_TEST_CENTRAL_E2E_BINARY="$dir/plainpost-central-e2e" PLAINPOST_REQUIRE_CENTRAL_E2E=1 \
		go test ./cmd/plainpost-sync-node -run '^Test(LiveCentralLink(EndToEnd|EraseDeletesTheLink|AgainstAnOlderCentral)|CentralAndNodeAgreeOnRelayRefusals)$' -count=1 -v ${PLAINPOST_INTEROP_GOFLAGS:-}) \
	| tee "$dir/output" || status=$?
[[ $status -eq 0 ]] || die "go test exited with $status"
for name in "${tests[@]}"; do
	grep -q -- "^--- PASS: Test$name " "$dir/output" || die "Test$name didn't pass"
done
printf 'Central link interop: all %d tests passed\n' "${#tests[@]}"
