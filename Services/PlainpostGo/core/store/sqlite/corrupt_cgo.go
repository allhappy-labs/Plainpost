//go:build cgo

package sqlite

import (
	"errors"

	sqlite3 "github.com/mattn/go-sqlite3"
)

// sqliteCorrupt reads SQLite's own result code: any SQLITE_CORRUPT (the primary code, which covers _VTAB,
// _SEQUENCE and _INDEX). The message can't be relied on: FTS5 in newer SQLite (macOS's 3.53) reports its damage
// with its own text ("fts5: corrupt structure record for table …"), older builds with "database disk image is
// malformed".
func sqliteCorrupt(err error) bool {
	var e sqlite3.Error
	return errors.As(err, &e) && e.Code == sqlite3.ErrCorrupt
}

// sqliteCorruptVTab is SQLITE_CORRUPT_VTAB: a virtual table (here the FTS5 search index) found its own data damaged.
func sqliteCorruptVTab(err error) bool {
	var e sqlite3.Error
	return errors.As(err, &e) && e.ExtendedCode == sqlite3.ErrCorruptVTab
}
