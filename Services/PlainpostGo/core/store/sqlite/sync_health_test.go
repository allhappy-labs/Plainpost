package sqlite

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The engine's health record round-trips through core_store_meta and comes with SyncStatus, per account; a reader
// sees what the writer wrote.
func TestSyncHealthRecordInSyncStatus(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := Open(ctx, dir, store.Writer)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, ok, err := db.SyncHealth(ctx, "acc-a"); err != nil || ok {
		t.Fatalf("before any pass: %v %v", ok, err)
	}
	record := SyncHealthRecord{State: "failing", Since: 1, Failures: 3, Problem: "offline", Reason: "r", Action: "retry",
		UpdatedAt: 2, Activity: &SyncActivityRecord{MailboxPath: "INBOX", Kind: "checking", StartedAt: 2}}
	if err := db.SetSyncHealth(ctx, "acc-a", record); err != nil {
		t.Fatal(err)
	}
	reader, err := Open(ctx, dir, store.Reader)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	states, err := reader.SyncStatus(ctx, []string{"acc-a", "acc-b"})
	if err != nil {
		t.Fatal(err)
	}
	if got := states[0].Health; got == nil || got.State != "failing" || got.Failures != 3 || got.Activity == nil || got.Activity.MailboxPath != "INBOX" {
		t.Fatalf("acc-a health: %+v", got)
	}
	if states[1].Health != nil {
		t.Fatalf("acc-b health: %+v", states[1].Health)
	}
	if err := db.DeleteSyncHealth(ctx, "acc-a"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := db.SyncHealth(ctx, "acc-a"); ok {
		t.Fatal("deleted record still read")
	}
}
