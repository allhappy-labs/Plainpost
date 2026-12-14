//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// storeTemplate is a fixture's file, kept to be copied: a big fixture is built once and each test that reads it takes
// a copy of its own, since the knobs a test turns on a store (splitPlan, splitTuning) belong to one *DB, and a copy
// costs a file write where the fixture cost its seeding (#111). Copies can be made, and read, in parallel.
type storeTemplate struct{ file []byte }

// freezeStore checkpoints src and keeps its file. src is not written to after this (the template doesn't follow it).
func freezeStore(t *testing.T, src *DB) *storeTemplate {
	t.Helper()
	// What src has written lives in its WAL until a checkpoint: the file alone is what gets copied.
	if _, err := src.db.ExecContext(context.Background(), `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	file, err := os.ReadFile(src.Path())
	if err != nil {
		t.Fatal(err)
	}
	return &storeTemplate{file: file}
}

// open opens a writer on a new copy of the template, in a directory of its own.
func (s *storeTemplate) open(t *testing.T) *DB {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, store.FileName), s.file, 0o600); err != nil {
		t.Fatal(err)
	}
	return openStore(t, dir, store.Writer)
}

var (
	freshOnce sync.Once
	freshFile []byte
	freshErr  error
)

// freshStoreFile is the file a writer creates in an empty directory, closed: the schema's creation costs the DDL of
// some 300 statements and a handful of fsyncs, and the tests open a fresh store some 1,500 times (#111).
func freshStoreFile(tb testing.TB) []byte {
	tb.Helper()
	freshOnce.Do(func() {
		dir, err := os.MkdirTemp("", "ppfresh")
		if err != nil {
			freshErr = err
			return
		}
		defer os.RemoveAll(dir)
		db, err := Open(context.Background(), dir, store.Writer)
		if err != nil {
			freshErr = err
			return
		}
		if err := db.Close(); err != nil {
			freshErr = err
			return
		}
		freshFile, freshErr = os.ReadFile(filepath.Join(dir, store.FileName))
	})
	if freshErr != nil {
		tb.Fatal(freshErr)
	}
	return freshFile
}

// seedFreshStore puts a fresh store's file in dir when dir exists and is empty, for the Open that follows to find
// (it opens a file with its schema as it is, which is all a fresh store is once created). Any other directory is left
// to Open.
func seedFreshStore(tb testing.TB, dir string) {
	tb.Helper()
	if entries, err := os.ReadDir(dir); err == nil && len(entries) == 0 {
		if err := os.WriteFile(filepath.Join(dir, store.FileName), freshStoreFile(tb), 0o600); err != nil {
			tb.Fatal(err)
		}
	}
}

var (
	rowsTemplatesMu sync.Mutex
	rowsTemplates   = map[string]*storeTemplate{}
)

// readOnlyRowsStore is rowsStore(tb, n, seed, legacy) for a test that only reads it: the store is seeded once for
// the whole run, and each test gets its own copy (two timing tests read the same 30,000 messages, #111).
func readOnlyRowsStore(t *testing.T, n int, seed uint64, legacy bool) *DB {
	t.Helper()
	key := fmt.Sprint(n, seed, legacy)
	rowsTemplatesMu.Lock()
	defer rowsTemplatesMu.Unlock()
	template, ok := rowsTemplates[key]
	if !ok {
		template = freezeStore(t, rowsStore(t, n, seed, legacy))
		rowsTemplates[key] = template
	}
	return template.open(t)
}
