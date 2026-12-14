package sqlite

import (
	"context"
	"testing"
)

func mmBackfill(t *testing.T, db *DB, account string) *NodeMirrorBackfill {
	t.Helper()
	value, err := db.NodeMirrorBackfill(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// #105: the backfill position is saved only for the bootstrap row's binding and generation, and goes with the row's
// binding (a rebind) and with the account (a purge); a re-seed makes it another generation's.
func TestTheMirrorBackfillPositionBelongsToItsBootstrap(t *testing.T) {
	ctx := context.Background()
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	mmSaveBootstrap(t, db, mmBootstrap(mmDefaultScope, "", true, "none"))
	position := NodeMirrorBackfill{NodeID: mmNode, LogicalMailboxID: mmLogical, Cursor: "c1"}

	if err := db.SaveNodeMirrorBackfill(ctx, mmAccount, &position); err != nil {
		t.Fatal(err)
	}
	if got := mmBackfill(t, db, mmAccount); got == nil || *got != position {
		t.Fatalf("saved %+v", got)
	}
	// Another generation's position isn't saved.
	stale := position
	stale.SnapshotGeneration, stale.Cursor = 7, "c2"
	if err := db.SaveNodeMirrorBackfill(ctx, mmAccount, &stale); err != nil {
		t.Fatal(err)
	}
	if got := mmBackfill(t, db, mmAccount); got == nil || got.Cursor != "c1" {
		t.Fatalf("after another generation's save %+v", got)
	}
	// Another binding is mirrorScopeChanged while the account is Node-backed for this one.
	other := position
	other.NodeID = mmOtherNode
	err := db.SaveNodeMirrorBackfill(ctx, mmAccount, &other)
	var row *NodeMirrorAccountBootstrap
	if reason, ok := AsRefusal(err); !ok || reason != RefusalMirrorScopeChanged {
		t.Fatalf("another binding: %v", err)
	}

	// A re-seed is a new generation: the saved position no longer belongs.
	mmApply(t, db, map[string]any{"kind": "SeedNodeMirrorAccount", "scope": mmDefaultScope, "accountExists": true})
	row, err = db.NodeMirrorBootstrap(ctx, mmAccount)
	if err != nil || row == nil {
		t.Fatalf("row %v %v", row, err)
	}
	if got := mmBackfill(t, db, mmAccount); got == nil || got.Belongs(*row) {
		t.Fatalf("after a re-seed %+v belongs to %+v", got, row)
	}

	// A rebind drops it.
	if err := db.SaveNodeMirrorBackfill(ctx, mmAccount, &NodeMirrorBackfill{NodeID: mmNode, LogicalMailboxID: mmLogical,
		SnapshotGeneration: row.SnapshotGeneration, Cursor: "c3"}); err != nil {
		t.Fatal(err)
	}
	mmNodeBacked(t, db, mmAccount, mmOtherNode, mmOtherLogical, "node")
	mmApply(t, db, map[string]any{"kind": "RebindNodeMirrorAccount", "scope": mmScope(mmAccount, mmOtherNode, mmOtherLogical), "accountExists": true})
	if got := mmBackfill(t, db, mmAccount); got != nil {
		t.Fatalf("after a rebind %+v", got)
	}

	// The account's purge drops it.
	if err := db.SaveNodeMirrorBackfill(ctx, mmAccount, &NodeMirrorBackfill{NodeID: mmOtherNode, LogicalMailboxID: mmOtherLogical, Exhausted: true}); err != nil {
		t.Fatal(err)
	}
	if mmBackfill(t, db, mmAccount) == nil {
		t.Fatal("not saved after the rebind")
	}
	if err := applyJournal(t, db, "PurgeAccountMail", map[string]any{"accountID": mmAccount}, nil); err != nil {
		t.Fatal(err)
	}
	if got := mmBackfill(t, db, mmAccount); got != nil {
		t.Fatalf("after the purge %+v", got)
	}

	// Nil drops it; dropping none is fine.
	if err := db.SaveNodeMirrorBackfill(ctx, mmAccount, nil); err != nil {
		t.Fatal(err)
	}
}
