package nodeclient

import (
	"time"

	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/wire"
)

// invitationRead is the fixture invitation read with message-001's row turned into the Node's placeholder for a
// message whose calendar part isn't parsed yet (revision is the placeholder kind), or left as it is (revision "").
func invitationRead(t *testing.T, placeholder string) []byte {
	t.Helper()
	var result wire.CalendarInvitationReadResult
	if err := wire.DecodeFamily(fixture(t, "invitationReadResult"), "invitation-read-result", &result); err != nil {
		t.Fatal(err)
	}
	if placeholder != "" {
		row := result.Invitations[0]
		result.Invitations = []wire.CalendarInvitation{{ID: row.ID, Event: row.Event, MessageID: row.MessageID, UID: row.UID,
			State: "unresolved", Revision: placeholder}}
	}
	return encodeFamily(t, "invitation-read-result", result)
}

func (c *changes) count(scope Scope) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, x := range c.list {
		if x.scope == scope {
			n++
		}
	}
	return n
}

// A Node placeholder (pending_parse, calendar_index_pending) isn't a final answer: the engine asks again on its own,
// every FetchRetry, without another call, and says calendarChanged{invitations} only when the answer changes.
func TestEnginePendingInvitationIsAskedAgainUntilResolved(t *testing.T) {
	for _, placeholder := range []string{calendar.InvitationPendingParse, calendar.InvitationIndexPending} {
		t.Run(placeholder, func(t *testing.T) {
			w := newWorld(t)
			e, _, seen := w.newEngine(true)
			if got, _ := e.Invitations(w.ctx, testAccount, []string{"message-001"}); len(got) != 0 {
				t.Fatalf("miss %v", got)
			}
			w.answer(200, invitationRead(t, placeholder))
			e.Pass(w.ctx)
			got, _ := e.Invitations(w.ctx, testAccount, []string{"message-001"})
			if len(got) != 1 || got[0].Revision != placeholder || seen.count(ScopeInvitations) != 1 {
				t.Fatalf("placeholder %+v changes %d", got, seen.count(ScopeInvitations))
			}
			seen.reset()
			// The same placeholder again: asked, nothing announced.
			w.answer(200, invitationRead(t, placeholder))
			w.clock.Advance(FetchRetry)
			e.Pass(w.ctx)
			if paths, _ := w.arrivals(); len(paths) != 2 || seen.count(ScopeInvitations) != 0 {
				t.Fatalf("second ask %v changes %d", paths, seen.count(ScopeInvitations))
			}
			// The real invitation: exactly one change, and the engine stops asking.
			w.answer(200, invitationRead(t, ""))
			w.clock.Advance(FetchRetry)
			e.Pass(w.ctx)
			got, _ = e.Invitations(w.ctx, testAccount, []string{"message-001"})
			if len(got) != 1 || got[0].Revision == placeholder || seen.count(ScopeInvitations) != 1 {
				t.Fatalf("resolved %+v changes %d", got, seen.count(ScopeInvitations))
			}
			w.clock.Advance(FetchRetry)
			e.Pass(w.ctx)
			if paths, _ := w.arrivals(); len(paths) != 3 {
				t.Fatalf("asked after the answer was final: %v", paths)
			}
		})
	}
}

// The re-asks are bounded: a placeholder that never resolves is asked PendingInvitationRetries times, then left to
// InvitationsTTL like any answer.
func TestEnginePendingInvitationRetriesAreBounded(t *testing.T) {
	w := newWorld(t)
	e, _, _ := w.newEngine(true)
	e.Invitations(w.ctx, testAccount, []string{"message-001"})
	for range PendingInvitationRetries + 3 {
		w.answer(200, invitationRead(t, calendar.InvitationPendingParse))
		e.Pass(w.ctx)
		w.clock.Advance(FetchRetry)
	}
	if paths, _ := w.arrivals(); len(paths) != 1+PendingInvitationRetries {
		t.Fatalf("asked %d times", len(paths))
	}
}

// R7 review nit: the re-ask counts don't outlive their use: a message that hit the cap is forgotten once InvitationsTTL
// governs it again (the trim drops it), and an account's are forgotten with its cached invitations.
func TestEnginePendingAsksAreForgotten(t *testing.T) {
	w := newWorld(t)
	e, _, _ := w.newEngine(true)
	e.Invitations(w.ctx, testAccount, []string{"message-001"})
	for range PendingInvitationRetries + 1 {
		w.answer(200, invitationRead(t, calendar.InvitationPendingParse))
		e.Pass(w.ctx)
		w.clock.Advance(FetchRetry)
	}
	count := func() int {
		e.mu.Lock()
		defer e.mu.Unlock()
		return len(e.pendingAsks)
	}
	if n := count(); n != 1 {
		t.Fatalf("%d re-ask entries at the cap", n)
	}
	w.clock.Advance(InvitationsTTL + time.Hour)
	e.Pass(w.ctx)
	if n := count(); n != 0 {
		t.Fatalf("%d re-ask entries kept after the cap and InvitationsTTL", n)
	}
	e.pendingAsk(testAccount, "message-002", true)
	e.forgetPendingAsks(testAccount)
	if n := count(); n != 0 {
		t.Fatalf("%d re-ask entries kept after the account's invitations were forgotten", n)
	}
}
