//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

func activityRecord(account, thread, target, operation string, at time.Time) ActivityRecord {
	return ActivityRecord{AccountID: account, ThreadID: thread, At: at, Origin: "human", Surface: "ui", Action: "mail.archive",
		TargetKind: "message", TargetID: target, Result: "applied", OperationID: operation}
}

// TestActivityLogPagesFiltersAndKeepsOneEntryPerOperation: newest first in pages, by account and conversation; a
// retried operation logs nothing twice; the device ID is minted once.
func TestActivityLogPagesFiltersAndKeepsOneEntryPerOperation(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	ctx := context.Background()
	now := time.Unix(1_795_000_000, 0).UTC()
	if device, err := db.ActivityDeviceID(ctx); err != nil || device != "" {
		t.Fatalf("device before the first entry = %q, %v", device, err)
	}
	first, err := db.AppendActivity(ctx, []ActivityRecord{
		activityRecord("acc", "t1", "m1", "op1", now), activityRecord("acc", "t2", "m2", "op2", now),
		activityRecord("other", "t3", "m3", "", now),
	}, now)
	if err != nil || len(first) != 36 {
		t.Fatalf("append = %q, %v", first, err)
	}
	again, err := db.AppendActivity(ctx, []ActivityRecord{activityRecord("acc", "t1", "m1", "op1", now)}, now)
	if err != nil || again != first {
		t.Fatalf("retried append = %q (device %q), %v", again, first, err)
	}
	rows, more, err := db.ActivityPage(ctx, ActivityQuery{Limit: 10})
	if err != nil || more || len(rows) != 3 || rows[0].TargetID != "m3" || rows[2].TargetID != "m1" {
		t.Fatalf("page = %+v more %v, %v", rows, more, err)
	}
	page, more, err := db.ActivityPage(ctx, ActivityQuery{AccountID: "acc", Limit: 1})
	if err != nil || !more || len(page) != 1 || page[0].TargetID != "m2" {
		t.Fatalf("first account page = %+v more %v, %v", page, more, err)
	}
	page, more, err = db.ActivityPage(ctx, ActivityQuery{AccountID: "acc", Before: page[0].Seq, Limit: 1})
	if err != nil || more || len(page) != 1 || page[0].TargetID != "m1" || page[0].ThreadID != "t1" || page[0].OperationID != "op1" {
		t.Fatalf("second account page = %+v more %v, %v", page, more, err)
	}
	page, _, err = db.ActivityPage(ctx, ActivityQuery{ThreadID: "t2", Limit: 5})
	if err != nil || len(page) != 1 || page[0].TargetID != "m2" {
		t.Fatalf("conversation page = %+v, %v", page, err)
	}
	if _, _, err := db.ActivityPage(ctx, ActivityQuery{Limit: ActivityPageMax + 1}); err == nil {
		t.Fatal("a page over the bound was read")
	}
}

// TestActivityLogIsAppendOnlyAndKeeps400Days: no row changes; an append prunes what is past the retention.
func TestActivityLogIsAppendOnlyAndKeeps400Days(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	ctx := context.Background()
	now := time.Unix(1_795_000_000, 0).UTC()
	old := now.Add(-ActivityRetention - time.Second)
	kept := now.Add(-ActivityRetention + time.Hour)
	if _, err := db.AppendActivity(ctx, []ActivityRecord{activityRecord("acc", "", "old", "", old), activityRecord("acc", "", "kept", "", kept)}, old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`UPDATE core_activity SET result = 'rejected'`); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("an entry changed: %v", err)
	}
	if _, err := db.AppendActivity(ctx, []ActivityRecord{activityRecord("acc", "", "new", "", now)}, now); err != nil {
		t.Fatal(err)
	}
	rows, _, err := db.ActivityPage(ctx, ActivityQuery{Limit: 10})
	if err != nil || len(rows) != 2 || rows[0].TargetID != "new" || rows[1].TargetID != "kept" {
		t.Fatalf("after the prune %+v, %v", rows, err)
	}
}

// TestActivityLogIsCarriedOverASchemaBump: core_activity is durable, so a bump keeps every entry, its seq, and the
// device ID the entries name; the next entry numbers after them.
func TestActivityLogIsCarriedOverASchemaBump(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	ctx := context.Background()
	now := time.Unix(1_795_000_000, 0).UTC()
	db := openStore(t, dir, store.Writer)
	device, err := db.AppendActivity(ctx, []ActivityRecord{activityRecord("acc", "t1", "m1", "op1", now), activityRecord("acc", "t1", "m2", "op2", now)}, now)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db.db, `PRAGMA user_version = 999`)
	_ = db.Close()

	db = openStore(t, dir, store.Writer)
	if !db.WasReset() {
		t.Fatal("WasReset = false")
	}
	rows, _, err := db.ActivityPage(ctx, ActivityQuery{Limit: 10})
	if err != nil || len(rows) != 2 || rows[0].Seq != 2 || rows[1].TargetID != "m1" || rows[1].ThreadID != "t1" || rows[1].OperationID != "op1" {
		t.Fatalf("carried %+v, %v", rows, err)
	}
	if carried, err := db.ActivityDeviceID(ctx); err != nil || carried != device {
		t.Fatalf("device after the bump = %q (was %q), %v", carried, device, err)
	}
	if _, err := db.AppendActivity(ctx, []ActivityRecord{activityRecord("acc", "", "m3", "", now)}, now); err != nil {
		t.Fatal(err)
	}
	rows, _, _ = db.ActivityPage(ctx, ActivityQuery{Limit: 1})
	if len(rows) != 1 || rows[0].Seq != 3 {
		t.Fatalf("the next entry after the carry-over: %+v", rows)
	}
}

// TestPurgeAccountMailErasesItsActivity: an account's entries go with it; another account's stay.
func TestPurgeAccountMailErasesItsActivity(t *testing.T) {
	db := journalStore(t)
	ctx := context.Background()
	now := time.Unix(5000, 0).UTC()
	if _, err := db.AppendActivity(ctx, []ActivityRecord{activityRecord("acc", "", "m1", "", now), activityRecord("other", "", "m2", "", now)}, now); err != nil {
		t.Fatal(err)
	}
	applyJournal(t, db, "PurgeAccountMail", map[string]any{"accountID": "acc"}, nil)
	rows, _, err := db.ActivityPage(ctx, ActivityQuery{Limit: 10})
	if err != nil || len(rows) != 1 || rows[0].AccountID != "other" {
		t.Fatalf("after the purge %+v, %v", rows, err)
	}
}

// TestActivityCollapsesADraftsSavesByOneActor: saves within the window by the same actor are one entry; another
// actor's, a later one's, or another action's are their own.
func TestActivityCollapsesADraftsSavesByOneActor(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	ctx := context.Background()
	now := time.Unix(1_795_000_000, 0).UTC()
	save := func(at time.Time, origin, run string) ActivityRecord {
		return ActivityRecord{AccountID: "acc", At: at, Origin: origin, RunID: run, Action: "draft.update", TargetKind: "draft",
			TargetID: "d1", Result: "applied", CollapseWithin: 10 * time.Minute}
	}
	for _, record := range []ActivityRecord{
		save(now, "human", ""), save(now.Add(time.Minute), "human", ""), // one entry
		save(now.Add(2*time.Minute), "agent", "run-1"), // another actor
		save(now.Add(3*time.Minute), "human", ""),      // the newest was the agent's
		save(now.Add(20*time.Minute), "human", ""),     // past the window
	} {
		if _, err := db.AppendActivity(ctx, []ActivityRecord{record}, record.At); err != nil {
			t.Fatal(err)
		}
	}
	rows, _, err := db.ActivityPage(ctx, ActivityQuery{Limit: 10})
	if err != nil || len(rows) != 4 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
}
