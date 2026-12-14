#!/usr/bin/env bash
set -euo pipefail
# The Go mail core's tests as the apps build it (Spec A, A3): against the platform SQLite, with the C archive's
# build tags, under the race detector (after a gofmt check of the whole module), plus the Node boundary check, then
# the Node's cgo-free build and vet.
# Without the tags core/store/sqlite and core/ffi fail on purpose (the bundled SQLite has no FTS5): this is the
# command docs/testing.md and the phase 4 plan's Verification name. Extra arguments go to `go test`.
# go test stops a package at 10 minutes unless told otherwise (core/store/sqlite alone ran 9 on an idle machine, #111):
# GO_TEST_TIMEOUT, else GOFLAGS's -timeout, else 30 minutes, as Scripts/test-contracts.sh has it. Extra arguments can
# still override it.
go_test_timeout="${GO_TEST_TIMEOUT:-30m}"
[[ "${GOFLAGS:-}" =~ -timeout=([^[:space:]]+) ]] && go_test_timeout="${BASH_REMATCH[1]}"
cd "$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)/../Services/PlainpostGo"
unformatted="$(gofmt -l .)"
if [[ -n "$unformatted" ]]; then
    echo "gofmt: these files need formatting (run gofmt -w):" >&2
    echo "$unformatted" >&2
    exit 1
fi
go test -race -timeout "$go_test_timeout" -tags "libsqlite3 sqlite_omit_load_extension" "$@" ./core/... ./internal/boundary/...
# On a Mac, mattn's darwin cgo flags link Homebrew's SQLite when it is installed, while the apps and the archive link
# Apple's, which behaves differently (R5: SQLITE_IOERR_VNODE on a renamed file, P5-S1's timings). So core/ffi runs
# again against the SDK's libsqlite3. The flags change the build ID, so the default GOCACHE keeps both builds apart.
if [[ "$(uname -s)" == "Darwin" ]] && sdk="$(xcrun --show-sdk-path 2>/dev/null)" && [[ -n "$sdk" ]]; then
    CGO_LDFLAGS="-L$sdk/usr/lib" CGO_CFLAGS="-isysroot $sdk" \
        go test -race -timeout "$go_test_timeout" -tags "libsqlite3 sqlite_omit_load_extension" "$@" ./core/ffi/...
fi
# The Node's tenancy check also reads core files (a context.Background() there loses the tenant); the rest of
# internal/node/postgres needs a live database and runs elsewhere.
go test -timeout "$go_test_timeout" -tags "libsqlite3 sqlite_omit_load_extension" -run '^TestDetachedContextsKeepTheTenant$' ./internal/node/postgres
CGO_ENABLED=0 go build ./...
CGO_ENABLED=0 go vet ./internal/... ./cmd/...
