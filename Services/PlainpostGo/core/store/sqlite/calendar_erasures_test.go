//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// P7-u3 review: PurgeAccountMail records the account's calendar erase in its own transaction; a refused purge records
// nothing; an account with mail state again reads Live; ForgetCalendarErasure drops it.
func TestPurgeAccountMailRecordsTheCalendarErasure(t *testing.T) {
	db := journalStore(t)
	ctx := context.Background()
	seedPurge(t, db)
	wantRefusal(t, applyJournal(t, db, "PurgeAccountMail", map[string]any{"accountID": "acc", "expectedDirectGeneration": 2}, nil),
		RefusalGenerationConflict, "stale generation")
	if pending, err := db.PendingCalendarErasures(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("a refused purge recorded %+v %v", pending, err)
	}
	applyJournal(t, db, "PurgeAccountMail", map[string]any{"accountID": "acc"}, nil)
	want := []PendingCalendarErasure{{AccountID: "acc"}}
	if pending, err := db.PendingCalendarErasures(ctx); err != nil || !reflect.DeepEqual(pending, want) {
		t.Fatalf("after the purge %+v %v", pending, err)
	}
	// The account is added again (its source comes back): its calendar is no longer the deleted account's.
	mmExec(t, db, `INSERT INTO account_mail_sources (account_id, kind, generation, mode_changed_at) VALUES ('acc', 'direct', 1, 0)`)
	if pending, err := db.PendingCalendarErasures(ctx); err != nil || len(pending) != 1 || !pending[0].Live {
		t.Fatalf("re-added %+v %v", pending, err)
	}
	if err := db.ForgetCalendarErasure(ctx, "acc"); err != nil {
		t.Fatal(err)
	}
	if pending, err := db.PendingCalendarErasures(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("after forgetting %+v %v", pending, err)
	}
}

// The record is an obligation, not a cache: a schema bump carries it over (other client values are not).
func TestVersionBumpCarriesTheCalendarErasureRecord(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	db := openStore(t, dir, store.Writer)
	mustExec(t, db.db, `INSERT INTO core_store_meta (key, value) VALUES ('client.carried.calendar-erase.acc_gone', '1'), ('client.switcher.x', 'y')`)
	mustExec(t, db.db, `PRAGMA user_version = 999`)
	_ = db.Close()

	db = openStore(t, dir, store.Writer)
	defer db.Close()
	if !db.WasReset() {
		t.Fatal("WasReset = false")
	}
	pending, err := db.PendingCalendarErasures(context.Background())
	if err != nil || !reflect.DeepEqual(pending, []PendingCalendarErasure{{AccountID: "acc_gone"}}) {
		t.Fatalf("carried %+v %v", pending, err)
	}
	if n := count(t, db.db, `SELECT count(*) FROM core_store_meta WHERE key = 'client.switcher.x'`); n != 0 {
		t.Fatalf("a non-carried client value came over")
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, store.FileName+".reset-*")); len(matches) != 0 {
		t.Fatalf("aside file kept: %v", matches)
	}
}
