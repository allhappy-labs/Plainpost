package actions

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Finding 4 of the slice 5 security review: Undo runs as whoever pressed it: the inverse is decided as that actor
// (an outside agent without a grant is refused, nothing undone) and journaled with that actor, never the entry's.
func TestUndoIsDecidedAndRunAsItsActor(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	e, r := newFake(&now, nil)
	store := e.cfg.Store.(fakeStore)
	agentJSON, _ := json.Marshal(askMail())
	agent := string(agentJSON)
	inbox := "INBOX"
	store.undo["entry"] = &sqlite.UndoEntry{ID: "entry", Actor: &agent, ExpiresAt: seconds(now.Add(time.Minute)), Operations: []string{"op-1"},
		Inverse: []sqlite.UndoInverse{{OperationID: "op-1", Kind: sqlite.MailIntentMove, MessageID: "a1", Folder: &inbox}}}
	store.intents["op-1"] = &sqlite.MailIntentRecord{OperationID: "op-1", AccountID: "acc-a", State: sqlite.MailIntentConfirmed}

	mcp := api.ActionActorSurfaceMcp
	var denied *DeniedError
	if _, err := e.Undo(context.Background(), api.Undo{EntryID: "entry", Actor: api.ActionActor{Origin: api.ActionActorOriginAgent, Surface: &mcp}}); !errors.As(err, &denied) ||
		denied.Reason != "grant_required" || len(r.undoers) != 0 {
		t.Fatalf("an outside agent's Undo = %v, undoers %v", err, r.undoers)
	}
	if _, err := e.Undo(context.Background(), api.Undo{EntryID: "entry", Actor: human()}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.undoers, []string{`{"origin":"human"}`}) {
		t.Fatalf("the inverse ran as %v, not the person who pressed Undo", r.undoers)
	}
	// An inverse into Trash is a trash for an agent: Ask Mail's Undo of a restore asks, so it is refused here.
	trash := "Trash"
	store.undo["entry"].Inverse[0].Folder = &trash
	if _, err := e.Undo(context.Background(), api.Undo{EntryID: "entry", Actor: askMail()}); !errors.As(err, &denied) || denied.Reason != "trash" {
		t.Fatalf("Ask Mail's Undo into Trash = %v", err)
	}
}
