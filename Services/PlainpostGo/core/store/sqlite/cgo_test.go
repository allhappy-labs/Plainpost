//go:build cgo && (libsqlite3 || sqlite_fts5 || fts5)

package sqlite

import "testing"

func requireSQLite(*testing.T) {}
