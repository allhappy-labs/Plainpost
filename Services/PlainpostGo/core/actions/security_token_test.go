package actions

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// The security review of slice 5 (2026-11-21): each test fails on the code before its fix.

func askMail() api.ActionActor {
	surface, run := api.ActionActorSurfaceAgentChat, "run-1"
	return api.ActionActor{Origin: api.ActionActorOriginAgent, Surface: &surface, RunID: &run}
}

var attended = api.ActionContext{Attended: true}

// Finding 1: Ask Mail proposed trash a1+a2, the person approved a2 only. The token approves that once, for that key:
// re-submitting it under another key (with a1, or with a2 again) is confirmation_invalid; the same key may retry its
// own selection, never another.
func TestAnApprovedTokenIsSpentByItsKeyAndSelection(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	e, r := newFake(&now, nil)
	trash := mailactionsv1.Action{Trash: &mailactionsv1.Trash{MessageIDs: []string{"a1", "a2"}}}
	asked, err := e.Perform(context.Background(), api.PerformAction{Action: trash, Actor: askMail(), Context: attended, IdempotencyKey: key})
	if err != nil || asked.ConfirmationToken == nil {
		t.Fatalf("asked %+v %v", asked, err)
	}
	approve := func(idempotencyKey string, selection ...string) api.ActionResult {
		t.Helper()
		result, err := e.Perform(context.Background(), api.PerformAction{Action: trash, Actor: askMail(), Context: attended, IdempotencyKey: idempotencyKey,
			Approval: &api.ActionApproval{ConfirmationToken: *asked.ConfirmationToken, Selection: selection}})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if got := approve(key, "a2"); got.Status != api.ActionResultStatusDone || !slices.Equal(r.calls, []string{"delete a2"}) {
		t.Fatalf("approved %+v, calls %v", got, r.calls)
	}
	for _, replay := range []struct {
		key       string
		selection []string
	}{{otherKey, []string{"a1"}}, {otherKey, []string{"a2"}}, {thirdKey, nil}, {key, []string{"a1"}}, {key, nil}} {
		got := approve(replay.key, replay.selection...)
		if got.Status != api.ActionResultStatusDenied || got.Reason == nil || *got.Reason != ReasonConfirmationInvalid {
			t.Fatalf("replay %+v: %+v", replay, got)
		}
	}
	if len(r.calls) != 1 {
		t.Fatalf("a replay ran: %v", r.calls)
	}
	if got := approve(key, "a2"); got.Status != api.ActionResultStatusDone {
		t.Fatalf("the approval's own retry: %+v", got)
	}
}

// Finding 2: a key is bound to the action and actor it first ran. A person's archive of a1 under K and Ask Mail's
// flag of a2 under K were one undo entry; now the second is refused before anything is journaled.
func TestAnIdempotencyKeyRunsOneActionByOneActor(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	e, r := newFake(&now, nil)
	title := "Archived"
	first := api.PerformAction{Action: archive("a1"), Actor: human(), Context: attended, IdempotencyKey: key, UndoTitle: &title}
	if _, err := e.Perform(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	var invalidErr *InvalidError
	for _, reuse := range []api.PerformAction{
		{Action: mailactionsv1.Action{Flag: &mailactionsv1.Flag{MessageIDs: []string{"a2"}}}, Actor: askMail(), Context: attended, IdempotencyKey: key, UndoTitle: &title},
		{Action: archive("a1"), Actor: askMail(), Context: attended, IdempotencyKey: key},
		{Action: archive("a1", "a2"), Actor: human(), Context: attended, IdempotencyKey: key},
	} {
		if _, err := e.Perform(context.Background(), reuse); !errors.As(err, &invalidErr) {
			t.Fatalf("reuse %+v = %v", reuse.Action, err)
		}
	}
	if len(r.calls) != 1 {
		t.Fatalf("a reuse journaled: %v", r.calls)
	}
	if _, err := e.Perform(context.Background(), first); err != nil || len(r.calls) != 2 {
		t.Fatalf("a retry of the first: %v, calls %v", err, r.calls)
	}
}
