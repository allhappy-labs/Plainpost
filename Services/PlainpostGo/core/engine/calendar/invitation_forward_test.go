package calendar

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
)

// TestInvitationsReaderForwardsItsPendingToTheWriter (P7-u3): a reader core (the Mac app's) can only Peek. On mail from
// before the calendar-parts hook its read answers no invitation and names the messages in pending; the app forwards
// them to the writer (Ingest), whose loop discovers them and says calendarChanged{invitations}; the reader then shows
// the invitation and nothing pending. A repeat Ingest of settled messages queues nothing (the discovery markers bound
// repeats) and says nothing. A message erased meanwhile is skipped. The writer's own read never answers pending.
func TestInvitationsReaderForwardsItsPendingToTheWriter(t *testing.T) {
	w := newMailWorld(t, []providertest.Message{
		{Raw: invitationMail("<fwd-review@example.test>", invitationRequest)},
		{Raw: plainMail("<fwd-plain@example.test>", "Forward plain")},
	})
	w.hookOn.Store(false) // mail from before P7-i1: nothing described
	w.sync()
	review, plain := w.id("Invitation: Review"), w.id("Forward plain")
	ctx := context.Background()

	ro, err := calendarsqlite.Open(ctx, w.calDir, store.Reader, calendarsqlite.Options{Epoch: "epoch-1", Now: w.clock.Now,
		Mail: deviceMail{db: w.mailDB, accounts: w.accounts}})
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	// The core's reader engine carries a discovery source too (directPartSource), which it never calls.
	reader := New(Config{Accounts: w.accounts, Direct: func(context.Context, string) (bool, error) { return true, nil }, Now: w.clock.Now,
		Parts: &lazyParts{device: w.device}})
	reader.Attach(ReadOnly(ro))
	defer reader.Close()
	read := func() (map[string][]string, []string) {
		t.Helper()
		got, pending, err := reader.InvitationsPending(ctx, testAccountID, []string{review, plain})
		if err != nil {
			t.Fatalf("reader Invitations: %v", err)
		}
		out := map[string][]string{}
		for _, inv := range got {
			out[inv.MessageID] = append(out[inv.MessageID], inv.State+"/"+inv.Revision)
		}
		return out, pending
	}

	logins := w.server.Logins()
	got, pending := read()
	if len(got) != 0 || !slices.Equal(slices.Sorted(slices.Values(pending)), slices.Sorted(slices.Values([]string{review, plain}))) {
		t.Fatalf("reader before the forward: %v, pending %v", got, pending)
	}
	if err := reader.Ingest(ctx, testAccountID, pending); err != nil || w.discovery(review) != "" {
		t.Fatalf("a reader's handle ingested: %v %q", err, w.discovery(review))
	}

	// The forward: the writer queues the discovery; its loop runs it and says calendarChanged{invitations}.
	if err := w.engine.Ingest(ctx, testAccountID, pending); err != nil {
		t.Fatal(err)
	}
	if w.server.Logins() != logins {
		t.Fatal("Ingest reached the provider itself")
	}
	before := w.changes.Load()
	w.engine.Pass(ctx)
	if w.changes.Load() == before {
		t.Fatal("no calendarChanged{invitations} after the forwarded discovery")
	}
	if w.discovery(review) != "discovered" || w.discovery(plain) != "discovered" {
		t.Fatalf("markers %q %q", w.discovery(review), w.discovery(plain))
	}
	got, pending = read()
	if len(got[review]) != 1 || strings.Contains(got[review][0], "pending_parse") || len(got[plain]) != 0 || len(pending) != 0 {
		t.Fatalf("reader after the forward: %v, pending %v", got, pending)
	}

	// A repeat forward of settled messages queues nothing and says nothing.
	logins, before = w.server.Logins(), w.changes.Load()
	if err := w.engine.Ingest(ctx, testAccountID, []string{review, plain}); err != nil {
		t.Fatal(err)
	}
	w.engine.mu.Lock()
	queued := len(w.engine.ingest[testAccountID])
	w.engine.mu.Unlock()
	w.engine.Pass(ctx)
	if queued != 0 || w.server.Logins() != logins || w.changes.Load() != before {
		t.Fatalf("a settled forward: queued %d, sessions %d, changes %d", queued, w.server.Logins()-logins, w.changes.Load()-before)
	}

	// The writer's own read never answers pending; an erased message in a forward is skipped.
	if _, pending, err := w.engine.InvitationsPending(ctx, testAccountID, []string{review, plain}); err != nil || pending != nil {
		t.Fatalf("writer read: pending %v, %v", pending, err)
	}
	if err := w.engine.Ingest(ctx, testAccountID, []string{review, "msg-erased-meanwhile"}); err != nil {
		t.Fatalf("a forward naming an erased message: %v", err)
	}
}

// TestInvitationsForwardOfStoredLeavesSaysChangedAtOnce: a leaf the hook stored but the writer hasn't ingested yet is
// ingested by the forward itself (no provider), which says calendarChanged{invitations} so the app reads again.
func TestInvitationsForwardOfStoredLeavesSaysChangedAtOnce(t *testing.T) {
	w := newMailWorld(t, []providertest.Message{{Raw: invitationMail("<fwd-stored@example.test>", invitationRequest)}})
	w.sync()
	review := w.id("Invitation: Review")
	w.engine.mu.Lock()
	delete(w.engine.ingest, testAccountID) // the hook's queue, lost (a restart)
	w.engine.mu.Unlock()
	before := w.changes.Load()
	if err := w.engine.Ingest(context.Background(), testAccountID, []string{review}); err != nil {
		t.Fatal(err)
	}
	if w.changes.Load() == before {
		t.Fatal("an inline ingest said nothing")
	}
	if got := w.invitations(review); len(got[review]) != 1 || strings.Contains(got[review][0], "pending_parse") {
		t.Fatalf("after the forward: %v", got)
	}
}
