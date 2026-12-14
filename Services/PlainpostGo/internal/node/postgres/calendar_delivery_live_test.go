package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func calendarLiveDeliveryStore(t *testing.T) (*Repository, calendar.Store) {
	t.Helper()
	r, s := calendarLiveStore(t)
	ctx := context.Background()
	if err := s.PutConnection(ctx, calendarLiveConnection(liveAccount), 0); err != nil {
		t.Fatal(err)
	}
	col := calendar.Collection{ID: "cal", Connection: calendarConnection, ProviderID: "/cal/", Writable: true}
	if err := s.PutCollections(ctx, liveAccount, calendarConnection, 1, []calendar.Collection{col}); err != nil {
		t.Fatal(err)
	}
	return r, s
}

// calendarLiveResponse is an admitted basic-CalDAV RSVP with frozen outputs.
func calendarLiveResponse(account identity.AccountID, id string, response calendar.Participation) calendar.OperationRecord {
	q := calendar.Command{OperationID: id, Connection: calendarConnection, Generation: 1, Event: "event-1", Invitation: "invite", Revision: "etag-1", Scope: "occurrence", Response: &response}
	body, _ := json.Marshal(q)
	source := calendar.Resource{Account: account, Connection: calendarConnection, Calendar: "cal", Kind: "caldav", ProviderID: "/cal/event.ics", Revision: "etag-1", Data: []byte("BEGIN:VCALENDAR original")}
	prepared := source
	prepared.Data = []byte("BEGIN:VCALENDAR PARTSTAT=" + string(response))
	mime := []byte("Message-ID: <calendar-" + id + "@example.test>\r\nContent-Type: text/calendar; method=REPLY\r\n\r\nexact MIME\r\nbody")
	return calendar.OperationRecord{Account: account, Command: q, Digest: sha256.Sum256(body), Generation: 1, RequestBody: body,
		Receipt: calendar.Receipt{OperationID: id, Owner: "email", Calendar: "pending", Delivery: "pending", Event: q.Event, Revision: q.Revision},
		Frozen: &calendar.FrozenOperation{Source: source, Prepared: prepared, Target: calendar.Collection{ID: "cal", Connection: calendarConnection, ProviderID: "/cal/", Writable: true}, TrustEpoch: 1, Attendee: "me@example.test", InvitationRevision: "invite-v1",
			Mail: calendar.MailSubmission{ID: id, MessageID: "<calendar-" + id + "@example.test>", From: "me@example.test", To: []string{"host@example.test"}, MIME: mime}}}
}

func TestCalendarLiveRecovery(t *testing.T) {
	r, s := calendarLiveDeliveryStore(t)
	ctx := context.Background()
	op := calendarLiveResponse(liveAccount, "op-1", "accepted")
	if _, err := s.BeginOperation(ctx, op); err != nil {
		t.Fatal(err)
	}
	t.Run("frozen outputs are exact and write-once", func(t *testing.T) {
		if err := s.SavePrepared(ctx, liveAccount, "op-1", op.Frozen.Prepared, op.Frozen.Mail); err != nil {
			t.Fatal(err)
		}
		changed := op.Frozen.Mail
		changed.MIME = []byte("regenerated")
		if err := s.SavePrepared(ctx, liveAccount, "op-1", op.Frozen.Prepared, changed); !errors.Is(err, calendar.ErrConflict) {
			t.Fatal("frozen MIME replaced", err)
		}
		got, err := s.Operation(ctx, liveAccount, "op-1")
		if err != nil || got.Frozen == nil || !bytes.Equal(got.Frozen.Mail.MIME, op.Frozen.Mail.MIME) || got.Frozen.Mail.MessageID != op.Frozen.Mail.MessageID || !bytes.Equal(got.Frozen.Prepared.Data, op.Frozen.Prepared.Data) || got.Frozen.Target.ID != "cal" || got.Frozen.TrustEpoch != 1 {
			t.Fatal(got.Frozen, err)
		}
		for _, statement := range []string{"UPDATE node_calendar_operations SET frozen_operation='changed'::bytea", "UPDATE node_calendar_operations SET intent_digest=NULL", "UPDATE node_calendar_operations SET hidden_provider_id='/cal/other.ics'"} {
			if _, err := r.pool.Exec(ctx, statement); err == nil {
				t.Fatal("database allowed frozen evidence overwrite", statement)
			}
		}
		providerOwned := calendarLiveResponse(liveAccount, "provider-with-mime", "tentative")
		providerOwned.Receipt.Delivery = "not_needed"
		if _, err := s.BeginOperation(ctx, providerOwned); !errors.Is(err, calendar.ErrInvalid) {
			t.Fatal("inconsistent frozen owner and MIME admitted", err)
		}
	})
	t.Run("claims are exclusive and leased", func(t *testing.T) {
		now := time.Now()
		var wg sync.WaitGroup
		var mu sync.Mutex
		total := 0
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rows, err := s.ClaimPending(ctx, "worker", now)
				if err != nil {
					t.Error(err)
				}
				mu.Lock()
				total += len(rows)
				mu.Unlock()
			}()
		}
		wg.Wait()
		if total != 1 {
			t.Fatal("claims", total)
		}
		if rows, err := s.ClaimPending(ctx, "worker", now.Add(time.Second)); err != nil || len(rows) != 0 {
			t.Fatal("leased work reclaimed", rows, err)
		}
	})
	t.Run("expired in-flight calendar write becomes reconciliation work", func(t *testing.T) {
		got, _ := s.Operation(ctx, liveAccount, "op-1")
		inFlight := got.Receipt
		inFlight.Calendar = "in_flight"
		if err := s.AdvanceOperation(ctx, liveAccount, "op-1", got.Receipt, inFlight); err != nil {
			t.Fatal(err)
		}
		rows, err := s.ClaimPending(ctx, "restart", time.Now().Add(time.Hour))
		if err != nil || len(rows) != 1 || rows[0].Receipt.Calendar != "uncertain" || rows[0].Receipt.Code != "reconciliation_required" || calendar.CanDispatch(rows[0].Receipt.Calendar) || rows[0].Attempts != 1 || rows[0].ReconcileAttempts != 1 {
			t.Fatal(rows, err)
		}
		pending := rows[0].Receipt
		pending.Calendar, pending.Code = "pending", ""
		if err := s.AdvanceOperation(ctx, liveAccount, "op-1", rows[0].Receipt, pending); !errors.Is(err, calendar.ErrConflict) {
			t.Fatal("uncertain work returned to dispatchable pending", err)
		}
		confirmed := rows[0].Receipt
		confirmed.Calendar, confirmed.Revision, confirmed.Code = "confirmed", "etag-2", ""
		if err := s.AdvanceOperation(ctx, liveAccount, "op-1", rows[0].Receipt, confirmed); err != nil {
			t.Fatal(err)
		}
		sending := confirmed
		sending.Delivery = "in_flight"
		if err := s.AdvanceOperation(ctx, liveAccount, "op-1", confirmed, sending); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("expired in-flight submission is uncertain and never reclaimed", func(t *testing.T) {
		for i := 0; i < 3; i++ {
			if rows, err := s.ClaimPending(ctx, "restart", time.Now().Add(time.Duration(2+i)*24*time.Hour)); err != nil || len(rows) != 0 {
				t.Fatal("SMTP phase returned for dispatch", rows, err)
			}
		}
		got, err := s.Operation(ctx, liveAccount, "op-1")
		if err != nil || got.Receipt.Calendar != "confirmed" || got.Receipt.Delivery != "uncertain" || got.Receipt.SentCopy != "unknown" || got.Receipt.Code != "acceptance_unknown" {
			t.Fatal(got.Receipt, err)
		}
		if !bytes.Equal(got.Frozen.Mail.MIME, op.Frozen.Mail.MIME) {
			t.Fatal("MIME changed across recovery")
		}
	})
	t.Run("Sent-copy failure is separate from acceptance", func(t *testing.T) {
		second := calendarLiveResponse(liveAccount, "op-2", "tentative")
		second.Command.Event, second.Receipt.Event = "event-2", "event-2"
		second.RequestBody, _ = json.Marshal(second.Command)
		second.Digest = sha256.Sum256(second.RequestBody)
		if _, err := s.BeginOperation(ctx, second); err != nil {
			t.Fatal(err)
		}
		steps := []func(*calendar.Receipt){
			func(x *calendar.Receipt) { x.Calendar = "in_flight" },
			func(x *calendar.Receipt) { x.Calendar, x.Revision = "confirmed", "etag-3" },
			func(x *calendar.Receipt) { x.Delivery = "in_flight" },
			func(x *calendar.Receipt) {
				x.Delivery, x.SentCopy, x.Code = "confirmed", "missing", "submission_accepted"
			},
		}
		current := second.Receipt
		for _, step := range steps {
			next := current
			step(&next)
			if err := s.AdvanceOperation(ctx, liveAccount, "op-2", current, next); err != nil {
				t.Fatal(err)
			}
			current = next
		}
		if rows, err := s.ClaimPending(ctx, "restart", time.Now().Add(30*24*time.Hour)); err != nil || len(rows) != 0 {
			t.Fatal("accepted SMTP requeued by Sent-copy failure", rows, err)
		}
		if got, err := s.Operation(ctx, liveAccount, "op-2"); err != nil || got.Receipt.Delivery != "confirmed" || got.Receipt.SentCopy != "missing" {
			t.Fatal(got.Receipt, err)
		}
	})
	t.Run("undispatched claim may return to pending; reconciliation is bounded", func(t *testing.T) {
		third := calendarLiveResponse(liveAccount, "op-3", "declined")
		third.Command.Event, third.Receipt.Event = "event-3", "event-3"
		third.RequestBody, _ = json.Marshal(third.Command)
		third.Digest = sha256.Sum256(third.RequestBody)
		if _, err := s.BeginOperation(ctx, third); err != nil {
			t.Fatal(err)
		}
		inFlight := third.Receipt
		inFlight.Calendar = "in_flight"
		if err := s.AdvanceOperation(ctx, liveAccount, "op-3", third.Receipt, inFlight); err != nil {
			t.Fatal(err)
		}
		if err := s.AdvanceOperation(ctx, liveAccount, "op-3", inFlight, third.Receipt); err != nil {
			t.Fatal("known-undispatched claim could not return to pending", err)
		}
		uncertain := inFlight
		if err := s.AdvanceOperation(ctx, liveAccount, "op-3", third.Receipt, uncertain); err != nil {
			t.Fatal(err)
		}
		if _, err := r.pool.Exec(ctx, "UPDATE node_calendar_operations SET calendar_state='uncertain',reconcile_attempts=12,lease_owner=NULL,lease_until=NULL WHERE operation_id='op-3'"); err != nil {
			t.Fatal(err)
		}
		if rows, err := s.ClaimPending(ctx, "restart", time.Now().Add(365*24*time.Hour)); err != nil || len(rows) != 0 {
			t.Fatal("unbounded reconciliation", rows, err)
		}
	})
	t.Run("disconnected generation is never claimed", func(t *testing.T) {
		fourth := calendarLiveResponse(liveAccount, "op-4", "accepted")
		fourth.Command.Event, fourth.Receipt.Event = "event-4", "event-4"
		fourth.RequestBody, _ = json.Marshal(fourth.Command)
		fourth.Digest = sha256.Sum256(fourth.RequestBody)
		if _, err := s.BeginOperation(ctx, fourth); err != nil {
			t.Fatal(err)
		}
		if err := s.Disconnect(ctx, liveAccount, calendarConnection, 1); err != nil {
			t.Fatal(err)
		}
		if rows, err := s.ClaimPending(ctx, "restart", time.Now().Add(365*24*time.Hour)); err != nil || len(rows) != 0 {
			t.Fatal("disconnected work claimed", rows, err)
		}
	})
}

func TestCalendarLiveRecoveryRepeatedClickDedupe(t *testing.T) {
	r, s := calendarLiveDeliveryStore(t)
	ctx := context.Background()
	first, err := s.BeginOperation(ctx, calendarLiveResponse(liveAccount, "first-click", "accepted"))
	if err != nil {
		t.Fatal(err)
	}
	second := calendarLiveResponse(liveAccount, "second-click", "accepted")
	got, err := s.BeginOperation(ctx, second)
	if err != nil || got.Receipt != first.Receipt {
		t.Fatal("same intent duplicated", got.Receipt, err)
	}
	if again, err := s.BeginOperation(ctx, second); err != nil || again.Receipt != first.Receipt {
		t.Fatal("alias replay changed", again.Receipt, err)
	}
	conflicting := calendarLiveResponse(liveAccount, "second-click", "declined")
	if _, err := s.BeginOperation(ctx, conflicting); !errors.Is(err, calendar.ErrConflict) {
		t.Fatal("alias accepted a different body", err)
	}
	polled, err := s.Operation(ctx, liveAccount, "second-click")
	if err != nil || polled.Receipt != first.Receipt || polled.Digest != second.Digest {
		t.Fatal(polled, err)
	}
	changed, err := s.BeginOperation(ctx, calendarLiveResponse(liveAccount, "decline-click", "declined"))
	if err != nil || changed.Receipt.OperationID != "decline-click" {
		t.Fatal("changed response must be a new intent", changed.Receipt, err)
	}
	var n int
	if err = r.pool.QueryRow(ctx, "SELECT count(*) FROM node_calendar_operations").Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	// A failed intent never absorbs an explicit user retry.
	failed := first.Receipt
	failed.Calendar, failed.Delivery, failed.Code = "failed", "not_needed", "conflict"
	if err = s.AdvanceOperation(ctx, liveAccount, "first-click", first.Receipt, failed); err != nil {
		t.Fatal(err)
	}
	retry, err := s.BeginOperation(ctx, calendarLiveResponse(liveAccount, "retry-click", "accepted"))
	if err != nil || retry.Receipt.OperationID != "retry-click" || retry.Receipt.Calendar != "pending" {
		t.Fatal("explicit retry aliased to failed intent", retry.Receipt, err)
	}
	// Operations and aliases are account scoped.
	if _, err := r.pool.Exec(ctx, "DROP INDEX node_account_singleton"); err != nil {
		t.Fatal(err)
	}
	other := mustAccountID("20000000-0000-0000-0000-000000000002")
	if _, err := r.pool.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1)", other.String()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first-click", "second-click", "retry-click"} {
		if _, err := s.Operation(ctx, other, id); !errors.Is(err, calendar.ErrNotFound) {
			t.Fatal("operation visible across accounts", id, err)
		}
	}
	foreign := calendarLiveResponse(liveAccount, "foreign-click", "accepted")
	foreign.Account = other
	if _, err := s.BeginOperation(ctx, foreign); err == nil {
		t.Fatal("foreign account admitted into another account's connection")
	}
}

func TestCalendarLiveRecoveryHiddenDeclinedCopy(t *testing.T) {
	_, s := calendarLiveDeliveryStore(t)
	ctx := context.Background()
	op := calendarLiveResponse(liveAccount, "decline-unseen", "declined")
	op.Frozen.Source.Revision, op.Frozen.Prepared.Revision = "", ""
	op.Frozen.Source.ProviderID, op.Frozen.Prepared.ProviderID = "/cal/copy.ics", "/cal/copy.ics"
	op.Frozen.Hidden = true
	if _, err := s.BeginOperation(ctx, op); err != nil {
		t.Fatal(err)
	}
	written := calendar.Resource{Account: liveAccount, Connection: calendarConnection, Calendar: "cal", ProviderID: "/cal/copy.ics", Kind: "caldav", Revision: "written", Data: []byte("hidden decline")}
	visible := calendar.Resource{Account: liveAccount, Connection: calendarConnection, Calendar: "cal", ProviderID: "/cal/visible.ics", Kind: "caldav", Revision: "v1", Data: []byte("visible")}
	if err := s.CommitBatch(ctx, liveAccount, calendarConnection, 1, "cal", calendar.Batch{Complete: true, Resources: []calendar.Resource{written, visible}, Checkpoint: "one"}); err != nil {
		t.Fatal(err)
	}
	current := op.Receipt
	for _, next := range []calendar.Receipt{{Calendar: "in_flight"}, {Calendar: "confirmed", Revision: "written"}} {
		step := current
		step.Calendar = next.Calendar
		if next.Revision != "" {
			step.Revision = next.Revision
		}
		if err := s.AdvanceOperation(ctx, liveAccount, op.Command.OperationID, current, step); err != nil {
			t.Fatal(err)
		}
		current = step
	}
	rows, err := s.Resources(ctx, liveAccount, []calendar.CalendarID{"cal"})
	if err != nil || len(rows) != 1 || rows[0].ProviderID != "/cal/visible.ics" {
		t.Fatal("declined unseen copy visible or other events hidden", rows, err)
	}
	hidden, err := s.(interface {
		CalendarResourceHidden(context.Context, calendar.Resource) (bool, error)
	}).CalendarResourceHidden(ctx, written)
	if err != nil || !hidden {
		t.Fatal(hidden, err)
	}
	// A later revision of that copy, such as a subsequent acceptance, is visible.
	written.Revision = "later"
	if err := s.CommitBatch(ctx, liveAccount, calendarConnection, 1, "cal", calendar.Batch{Complete: true, Resources: []calendar.Resource{written, visible}, Checkpoint: "two"}); err != nil {
		t.Fatal(err)
	}
	if rows, err = s.Resources(ctx, liveAccount, []calendar.CalendarID{"cal"}); err != nil || len(rows) != 2 {
		t.Fatal("changed copy remained hidden", rows, err)
	}
	if cols, err := s.Collections(ctx, liveAccount, nil); err != nil || len(cols) != 1 {
		t.Fatal("nil collection selection must list enabled calendars", cols, err)
	}
	if cols, err := s.Collections(ctx, liveAccount, []calendar.CalendarID{}); err != nil || len(cols) != 0 {
		t.Fatal("empty collection selection must select none", cols, err)
	}
}
