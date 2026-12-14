package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/internal/node/retention"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// calendarCreateRecord is an admitted new event on a basic CalDAV calendar, with
// invitation mail when mail is true.
func calendarCreateRecord(account identity.AccountID, id string, mail bool) calendar.OperationRecord {
	create := calendar.Create{Calendar: "cal", Title: "Planning", Repeat: "none", Guests: []string{}, Conference: "none",
		Start: calendar.CalendarTime{Kind: "date_time", Value: "2026-10-25T09:30:00", Timezone: "Europe/Zurich"},
		End:   calendar.CalendarTime{Kind: "date_time", Value: "2026-10-25T10:00:00", Timezone: "Europe/Zurich"}}
	q := calendar.Command{OperationID: id, Connection: calendarConnection, Generation: 1, Scope: "occurrence", Create: &create}
	body, _ := json.Marshal(q)
	source := calendar.Resource{Account: account, Connection: calendarConnection, Calendar: "cal", Kind: "caldav", ProviderID: "/cal/" + id + ".ics"}
	prepared := source
	prepared.Data = []byte("BEGIN:VCALENDAR " + id)
	receipt := calendar.Receipt{OperationID: id, Owner: "email", Calendar: "pending", Delivery: "not_needed", Event: calendar.EventID("event-" + id)}
	frozen := &calendar.FrozenOperation{Source: source, Prepared: prepared, Target: calendar.Collection{ID: "cal", Connection: calendarConnection, ProviderID: "/cal/", Writable: true}, TrustEpoch: 1, Attendee: "me@example.test"}
	if mail {
		receipt.Delivery = "pending"
		frozen.Mail = calendar.MailSubmission{ID: id, MessageID: "<" + id + "@example.test>", From: "me@example.test", To: []string{"ada@example.test"}, MIME: []byte("exact MIME")}
	}
	return calendar.OperationRecord{Account: account, Command: q, Digest: sha256.Sum256(body), Generation: 1, RequestBody: body, Receipt: receipt, Frozen: frozen}
}

func TestCalendarCreateFrozenRules(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	if !calendarFrozenValid(calendarCreateRecord(account, "a", false)) {
		t.Fatal("a basic CalDAV event without guests has nothing to mail")
	}
	if !calendarFrozenValid(calendarCreateRecord(account, "a", true)) {
		t.Fatal("frozen invitation refused")
	}
	withoutMail := calendarCreateRecord(account, "a", true)
	withoutMail.Frozen.Mail = calendar.MailSubmission{}
	if calendarFrozenValid(withoutMail) {
		t.Fatal("pending delivery without frozen mail accepted")
	}
	// Other operations with the email owner still carry their mail.
	edit := calendarCreateRecord(account, "a", false)
	edit.Command.Create, edit.Command.Edit = nil, &calendar.Edit{Title: "x"}
	if calendarFrozenValid(edit) {
		t.Fatal("an organizer update without mail accepted")
	}
}

func TestCalendarCreateIntentIsItsOperation(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	first, second := calendarCreateRecord(account, "a", false), calendarCreateRecord(account, "b", false)
	if calendarIntentDigest(first) == calendarIntentDigest(second) {
		t.Fatal("two identical new events folded into one")
	}
	if calendarIntentDigest(first) != calendarIntentDigest(calendarCreateRecord(account, "a", false)) {
		t.Fatal("one create's intent isn't stable")
	}
	editA, editB := calendarCreateRecord(account, "a", false), calendarCreateRecord(account, "b", false)
	editA.Command.Create, editA.Command.Edit = nil, &calendar.Edit{Title: "x"}
	editB.Command.Create, editB.Command.Edit = nil, &calendar.Edit{Title: "x"}
	if calendarIntentDigest(editA) != calendarIntentDigest(editB) {
		t.Fatal("repeated clicks of one edit no longer one intent")
	}
}

func TestCalendarOnlyACreateReturnsFromUncertain(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	create := calendarCreateRecord(account, "a", false)
	prior := create.Receipt
	prior.Calendar = "uncertain"
	next := prior
	next.Calendar = "pending"
	if !calendarReceiptTransition(create, prior, next) {
		t.Fatal("a create can't retry")
	}
	edit := calendarCreateRecord(account, "a", false)
	edit.Command.Create, edit.Command.Edit = nil, &calendar.Edit{Title: "x"}
	if calendarReceiptTransition(edit, prior, next) {
		t.Fatal("an edit could write twice")
	}
}

func liveInvitationCount(t *testing.T, r *Repository) int {
	t.Helper()
	count, err := countCreateInvitations(context.Background(), r.pool, liveAccount)
	if err != nil {
		t.Fatal(err)
	}
	return count
}

func TestCalendarLiveCreateJournal(t *testing.T) {
	r, s := calendarLiveDeliveryStore(t)
	ctx := context.Background()
	first, err := s.BeginOperation(ctx, calendarCreateRecord(liveAccount, "create-1", false))
	if err != nil {
		t.Fatal(err)
	}
	if first.Receipt.Calendar != "pending" || first.Receipt.Event != "event-create-1" || first.Receipt.Revision != "" || first.Command.Create == nil || first.Frozen == nil || first.ResolvedEvent != nil {
		t.Fatalf("%+v", first)
	}
	second, err := s.BeginOperation(ctx, calendarCreateRecord(liveAccount, "create-2", false))
	if err != nil || second.Receipt.OperationID != "create-2" {
		t.Fatalf("identical event folded: %+v %v", second.Receipt, err)
	}
	if again, err := s.BeginOperation(ctx, calendarCreateRecord(liveAccount, "create-1", false)); err != nil || again.Receipt != first.Receipt {
		t.Fatalf("exact retry: %+v %v", again.Receipt, err)
	}
	claimed, err := r.ClaimPending(ctx, "worker", time.Now())
	if err != nil || len(claimed) != 1 || claimed[0].Command.Create == nil {
		t.Fatalf("claim %+v %v", claimed, err)
	}
	next := claimed[0].Receipt
	next.Calendar = "in_flight"
	if err = s.AdvanceOperation(ctx, liveAccount, next.OperationID, claimed[0].Receipt, next); err != nil {
		t.Fatal(err)
	}
	done := next
	done.Calendar, done.Revision, done.Event = "confirmed", `"v1"`, "event-as-projected"
	if err = s.AdvanceOperation(ctx, liveAccount, next.OperationID, next, done); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Operation(ctx, liveAccount, next.OperationID); err != nil || got.Receipt.Event != "event-as-projected" || got.Receipt.Revision != `"v1"` {
		t.Fatalf("%+v %v", got.Receipt, err)
	}

	mailed, err := s.BeginOperation(ctx, calendarCreateRecord(liveAccount, "create-mail", true))
	if err != nil || mailed.Receipt.Delivery != "pending" || string(mailed.Frozen.Mail.MIME) != "exact MIME" {
		t.Fatalf("%+v %v", mailed, err)
	}

	// A rejected create is journaled with no payload and is never claimed.
	rejected := calendarCreateRecord(liveAccount, "create-rejected", false)
	rejected.Frozen = nil
	if rejected, err = s.BeginOperation(ctx, rejected); err != nil {
		t.Fatal(err)
	}
	failed := rejected.Receipt
	failed.Calendar, failed.Code = "failed", calendar.CreateCodeIdentityRequired
	if err = s.AdvanceOperation(ctx, liveAccount, "create-rejected", rejected.Receipt, failed); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Operation(ctx, liveAccount, "create-rejected"); err != nil || got.Receipt.Code != calendar.CreateCodeIdentityRequired {
		t.Fatalf("%+v %v", got.Receipt, err)
	}
	at := time.Now()
	for pass := 0; pass < 64; pass++ {
		at = at.Add(time.Hour)
		ops, err := r.ClaimPending(ctx, "worker", at)
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range ops {
			if op.Receipt.OperationID == "create-rejected" {
				t.Fatal("a rejected create was claimed")
			}
		}
	}

	// An uncertain create on its last read can't be claimed again, even with its
	// invitation still pending, so it must not keep its guests.
	stuck := calendarCreateRecord(liveAccount, "create-stuck", true)
	if _, err = s.BeginOperation(ctx, stuck); err != nil {
		t.Fatal(err)
	}
	if _, err = r.pool.Exec(ctx, "UPDATE node_calendar_operations SET calendar_state='uncertain',reconcile_attempts=$1 WHERE account_id=$2 AND operation_id='create-stuck'", calendar.MaxReconcileAttempts, liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	// Text that reads like the member isn't the member: an edit stays.
	edit := calendarCreateRecord(liveAccount, "edit-keep", false)
	edit.Command.Create, edit.Command.Event, edit.Command.Revision = nil, "event-keep", "r1"
	edit.Command.Edit = &calendar.Edit{Title: `"create":{}`}
	edit.RequestBody, _ = json.Marshal(edit.Command)
	edit.Digest = sha256.Sum256(edit.RequestBody)
	edit.Frozen = nil
	edit.Receipt.Calendar, edit.Receipt.Event, edit.Receipt.Revision = "pending", "event-keep", "r1"
	if _, err = r.pool.Exec(ctx, "INSERT INTO node_calendar_operations(account_id,operation_id,connection_id,connection_generation,request_digest,command,request_body,delivery_owner,calendar_state,delivery_state,event_id) VALUES($1,'edit-keep',$2,1,$3,$4,$5,'email','failed','not_needed','event-keep')", liveAccount.String(), string(calendarConnection), edit.Digest[:], edit.RequestBody, edit.RequestBody); err != nil {
		t.Fatal(err)
	}
	// The allowance counts only mail Plainpost sends, by recipient.
	guests := calendarCreateRecord(liveAccount, "create-count", true)
	guests.Command.Create.Guests = []string{"a@example.test", "b@example.test"}
	guests.RequestBody, _ = json.Marshal(guests.Command)
	guests.Digest = sha256.Sum256(guests.RequestBody)
	if _, err = s.BeginOperation(ctx, guests); err != nil {
		t.Fatal(err)
	}
	if count := liveInvitationCount(t, r); count != 2 {
		t.Fatalf("count %d", count)
	}
	// BeginOperation refuses what would go past the allowance, under its lock.
	over := calendarCreateRecord(liveAccount, "create-over", true)
	over.Frozen.Mail.To = make([]string, calendar.MaxDailyInvitations-1)
	for i := range over.Frozen.Mail.To {
		over.Frozen.Mail.To[i] = "g" + strconv.Itoa(i) + "@example.test"
	}
	// A tenant's own allowance is what counts.
	tenant := calendarCreateRecord(liveAccount, "create-tenant", true)
	tenant.InvitationAllowance = 2
	if _, err = s.BeginOperation(ctx, tenant); !errors.Is(err, calendar.ErrCreateInvitationAllowance) {
		t.Fatalf("tenant allowance: %v", err)
	}
	if _, err = s.BeginOperation(ctx, over); !errors.Is(err, calendar.ErrCreateInvitationAllowance) {
		t.Fatalf("over the allowance: %v", err)
	}
	if _, err = s.Operation(ctx, liveAccount, "create-over"); !errors.Is(err, calendar.ErrNotFound) {
		t.Fatalf("refused create was journaled: %v", err)
	}

	// Retention: finished creates go; live ones and other operations stay.
	future := time.Now().Add(time.Hour)
	deleted, err := r.PruneFinished(ctx, retention.KindCalendarCreates, future, 100)
	if err != nil || deleted < 1 {
		t.Fatalf("deleted %d, %v", deleted, err)
	}
	if _, err = s.Operation(ctx, liveAccount, "create-rejected"); !errors.Is(err, calendar.ErrNotFound) {
		t.Fatalf("finished create kept: %v", err)
	}
	if _, err = s.Operation(ctx, liveAccount, "create-stuck"); !errors.Is(err, calendar.ErrNotFound) {
		t.Fatalf("a create past its last read kept its guests: %v", err)
	}
	if _, err = s.Operation(ctx, liveAccount, "edit-keep"); err != nil {
		t.Fatalf("an edit was pruned as a create: %v", err)
	}
	if _, err = s.Operation(ctx, liveAccount, "create-mail"); err != nil {
		t.Fatalf("a create with mail still to send was pruned: %v", err)
	}
}
