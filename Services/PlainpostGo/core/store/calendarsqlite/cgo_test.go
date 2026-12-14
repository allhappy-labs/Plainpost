//go:build cgo && (libsqlite3 || sqlite_fts5 || fts5)

package calendarsqlite

import "testing"

func requireSQLite(*testing.T) {}
