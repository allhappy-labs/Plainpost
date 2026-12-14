// Package store holds the mail core's storage ports (Spec A, A3): what an engine needs from the file that holds
// mail on a device, `core-mail.sqlite`. It has no SQL and no driver; core/store/sqlite implements it and is the one
// core package allowed github.com/mattn/go-sqlite3 and database/sql (internal/boundary pins both).
//
// One process opens the file as the writer (the iPhone app, or the Mac service); other processes on the same
// device open it as readers (the Mac app, the CLI). Only the writer creates the schema, and only the writer wipes
// the file when its schema version isn't the one this build expects: the core has no migration code, so a version
// change means a resync (phase 4 plan, decision 11).
package store

import (
	"errors"
	"fmt"
)

// FileName is the core's database file inside the data directory the host passes.
const FileName = "core-mail.sqlite"

// Role says how a process opens the store.
type Role int

const (
	// Reader opens an existing file read-only and never creates, migrates or wipes it.
	Reader Role = iota + 1
	// Writer creates the file and its schema, wipes it on a version mismatch, and is the only process that
	// writes it.
	Writer
)

func (r Role) String() string {
	switch r {
	case Reader:
		return "reader"
	case Writer:
		return "writer"
	default:
		return fmt.Sprintf("Role(%d)", int(r))
	}
}

// Store is an open core database.
type Store interface {
	// Role is how this store was opened.
	Role() Role
	// WasReset reports that the writer's open found a file with another schema version (or an unreadable one),
	// deleted it and created an empty one. The engine then emits StoreReset so the host drops what it read
	// from the old file (decision 11). Always false for a reader.
	WasReset() bool
	// Close releases the file.
	Close() error
}

// SchemaMismatchError is a reader's open of a file that the writer hasn't created yet, or that has another
// schema version. A reader never fixes that itself: the host retries once the writer has opened (and, when
// needed, reset) the file.
type SchemaMismatchError struct {
	Path  string
	Found int // 0 when the file doesn't exist or has no schema yet
	Want  int
}

func (e *SchemaMismatchError) Error() string {
	if e.Found == 0 {
		return fmt.Sprintf("core store %s: no schema yet (want version %d); open the writer first", e.Path, e.Want)
	}
	return fmt.Sprintf("core store %s: schema version %d, want %d; the writer resets it", e.Path, e.Found, e.Want)
}

// ErrCorrupt is a store whose file SQLite found damaged (SQLITE_CORRUPT, SQLITE_CORRUPT_VTAB, or SQLITE_NOTADB once
// the file was open): a read or write of the damaged pages fails with "database disk image is malformed". The writer
// stops writing once it has seen it (more writes can spread the damage), and core/ffi answers store_corrupt, so the
// host offers Reset Mail Storage, which holds the file aside and carries its user content over (STO-5).
var ErrCorrupt = errors.New("core store: the database file is corrupt")
