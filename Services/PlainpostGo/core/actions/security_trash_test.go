package actions

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// Finding 3 of the slice 5 security review: a move is a move to Trash as the device reads Trash: "Deleted Items" on
// an account that also has "Trash", and any destination on an account with no cached mailboxes (unknown). An agent's
// such move asks.
func TestAnAgentsMoveToAnyTrashOrAnUnknownFolderAsks(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	e, r := newFake(&now, nil)
	for _, c := range []struct {
		target, destination string
	}{{"a1", "Deleted Items"}, {"a1", "Trash"}, {"c1", "Trash"}, {"c1", "Projects"}} {
		move := mailactionsv1.Action{Move: &mailactionsv1.Move{MessageIDs: []string{c.target}, Destination: c.destination}}
		got, err := e.Perform(context.Background(), api.PerformAction{Action: move, Actor: askMail(), Context: attended, IdempotencyKey: key})
		if err != nil || got.Status != api.ActionResultStatusNeedsConfirmation || *got.Reason != "trash" {
			t.Fatalf("%+v: %+v %v", c, got, err)
		}
	}
	move := mailactionsv1.Action{Move: &mailactionsv1.Move{MessageIDs: []string{"a1"}, Destination: "Projects"}}
	if got, err := e.Perform(context.Background(), api.PerformAction{Action: move, Actor: askMail(), Context: attended, IdempotencyKey: key}); err != nil ||
		got.Status != api.ActionResultStatusDone || len(r.calls) != 1 {
		t.Fatalf("a move to a known ordinary folder: %+v %v", got, err)
	}
}
