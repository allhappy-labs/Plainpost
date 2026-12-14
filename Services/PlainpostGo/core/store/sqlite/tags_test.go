//go:build cgo && !libsqlite3 && !sqlite_fts5 && !fts5

package sqlite

import "testing"

// Without the libsqlite3 tag the driver compiles its own bundled SQLite, which has no FTS5 unless sqlite_fts5 is
// set, and isn't the SQLite the apps link. The store's tests need the archive's tags, so they don't build here;
// this one says how to run them.
func TestNeedsTheCoreArchiveBuildTags(t *testing.T) {
	t.Fatal(`core/store/sqlite tests run against the platform SQLite: go test -tags "libsqlite3 sqlite_omit_load_extension" ./core/...`)
}
