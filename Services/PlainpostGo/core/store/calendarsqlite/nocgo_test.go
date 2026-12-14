//go:build !cgo

package calendarsqlite

import "testing"

// requireSQLite skips without cgo: the driver is then a stub that fails every open. The Node's CGO_ENABLED=0
// test runs build this package but can't exercise it.
func requireSQLite(t *testing.T) {
	t.Helper()
	t.Skip("core/store/calendarsqlite needs cgo (and the tags \"libsqlite3 sqlite_omit_load_extension\")")
}
