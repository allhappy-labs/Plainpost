package clientapi

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// calendarStoppedMail simulates SMTP DATA in progress when the worker lifetime
// is hard-stopped: the submission was attempted and its acknowledgement lost.
type calendarStoppedMail struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
}

func (m *calendarStoppedMail) Submit(ctx context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, _ calendar.MailSubmission) (provider.OperationOutcome, error) {
	if e := calendar.CheckDispatchFence(ctx); e != nil {
		return provider.OperationOutcome{}, e
	}
	m.mu.Lock()
	m.calls++
	first := m.calls == 1
	m.mu.Unlock()
	if first {
		close(m.entered)
	}
	<-ctx.Done()
	return provider.OperationOutcome{}, errors.New("connection reset during DATA")
}

func (m *calendarStoppedMail) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

// A hard worker stop during SMTP DATA leaves the admitted response durably
// uncertain; later worker lifetimes never resend it, and receipt reads and
// exact replay keep returning the same receipt, including from a runtime that
// has lost an owner and therefore admits no new commands.
func TestCalendarLiveHardWorkerStopKeepsUncertainWorkAndNeverResends(t *testing.T) {
	f := newCalendarLiveFixture(t, "me@example.test", responseICS, 14)
	ctx := context.Background()
	delta := mail.ProviderDelta{LogicalMailbox: f.conn.SendingMailbox, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, Revision: 1, Cursor: "c", Messages: []mail.Message{{ID: "worker-stop-message", ThreadID: "worker-stop-thread", From: []mail.Address{{Mailbox: "host@example.test"}}, To: []mail.Address{{Mailbox: "me@example.test"}}, ReceivedAt: time.Now()}}, Memberships: []mail.Membership{{LogicalMailbox: f.conn.SendingMailbox, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, RawID: "1", MessageID: "worker-stop-message"}}}
	if _, e := f.repo.CommitProjectionDelta(ctx, f.account, delta); e != nil {
		t.Fatal(e)
	}
	invitations, e := ical.ParseInvitations(f.source.Data)
	if e != nil {
		t.Fatal(e)
	}
	inv := invitations[0]
	inv.ID, inv.Event, inv.MessageID, inv.Method, inv.State, inv.AttendeeAddress = "worker-stop-invite", "worker-stop-invitation-identity", "worker-stop-message", "REQUEST", "actionable", f.conn.AttendeeAddress
	if e = f.repo.UpsertInvitations(ctx, f.account, inv.MessageID, []calendar.Invitation{inv}); e != nil {
		t.Fatal(e)
	}
	principal := clientAPIHTTPPrincipalForPolicy()
	principal.AccountID = f.account
	capabilities, e := f.service.CalendarCapabilities(ctx, principal)
	if e != nil || !capabilities.Enabled {
		t.Fatal("assembled runtime hid calendar", capabilities, e)
	}
	status := calendar.Participation("accepted")
	q := calendar.Command{OperationID: "worker-stop-op", Connection: f.conn.ID, Generation: 1, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: &status}
	admitted, e := f.service.SubmitCalendar(ctx, principal, CalendarCommandRequest{Command: q})
	if e != nil || admitted.Receipt.Calendar != "pending" || admitted.Receipt.Delivery != "pending" {
		t.Fatal(admitted, e)
	}

	// The durable worker lifetime owns admitted work.
	sender := &calendarStoppedMail{entered: make(chan struct{})}
	f.runtime.Worker = f.worker(sender, time.Now())
	f.runtime.StartInvitations = func(ctx context.Context, _ identity.AccountID) <-chan struct{} {
		done, _ := f.runtime.Worker.Start(ctx)
		return done
	}
	f.runtime.StartWorkers(ctx, f.account)
	select {
	case <-sender.entered:
	case <-time.After(10 * time.Second):
		f.runtime.StopWorkers(ctx)
		t.Fatal("worker did not process admitted work")
	}
	mid, e := f.repo.Operation(ctx, f.account, q.OperationID)
	if e != nil || mid.Receipt.Calendar != "confirmed" || mid.Receipt.Delivery != "in_flight" || f.provider.writes != 1 {
		t.Fatal("worker did not reach the SMTP phase", mid.Receipt, e, f.provider.writes)
	}
	stop, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if e = f.runtime.StopWorkers(stop); e != nil {
		t.Fatal("hard worker stop did not await the admitted transition", e)
	}
	stopped, e := f.repo.Operation(ctx, f.account, q.OperationID)
	if e != nil || stopped.Receipt.Calendar != "confirmed" || stopped.Receipt.Delivery != "uncertain" || stopped.Receipt.Code != "acceptance_unknown" || stopped.Frozen == nil {
		t.Fatal("worker stop lost durable uncertain state", stopped.Receipt, e)
	}

	// Later lifetimes after lease expiry never resend an unknown acknowledgement.
	for i := 1; i <= 3; i++ {
		if e = f.worker(sender, time.Now().Add(time.Duration(i)*24*time.Hour)).RunOnce(ctx); e != nil {
			t.Fatal(e)
		}
	}
	if sender.count() != 1 || f.provider.writes != 1 {
		t.Fatal("uncertain work was redispatched", sender.count(), f.provider.writes)
	}

	// A runtime missing an owner hides calendar and admits no new command, but
	// still serves receipts and exact replay of the admitted operation.
	lifetime := f.runtime.StartInvitations
	f.runtime.StartInvitations = nil
	if capabilities, e = f.service.CalendarCapabilities(ctx, principal); e != nil || capabilities.Enabled {
		t.Fatal("unassembled runtime still advertises calendar", capabilities, e)
	}
	fresh := q
	fresh.OperationID = "worker-stop-new-op"
	fresh.Invitation, fresh.Event = "worker-stop-other-invite", "worker-stop-other-identity"
	if _, e = f.service.SubmitCalendar(ctx, principal, CalendarCommandRequest{Command: fresh}); ProblemCategory(e) != ProblemUnavailable {
		t.Fatal("unassembled runtime admitted a new command", e)
	}
	if _, e = f.repo.Operation(ctx, f.account, fresh.OperationID); !errors.Is(e, calendar.ErrNotFound) {
		t.Fatal("rejected command left durable state", e)
	}
	polled, e := f.service.CalendarReceipts(ctx, principal, CalendarOperationReadRequest{OperationIDs: []string{q.OperationID}})
	if e != nil || len(polled.Receipts) != 1 || polled.Receipts[0] != stopped.Receipt {
		t.Fatal("receipt read after worker stop", polled, e)
	}
	for _, assembled := range []bool{false, true} {
		if assembled {
			f.runtime.StartInvitations = lifetime
		}
		if f.runtime.Assembled() != assembled {
			t.Fatal("runtime assembly did not follow its owners", assembled)
		}
		replay, e := f.service.SubmitCalendar(ctx, principal, CalendarCommandRequest{Command: q})
		if e != nil || replay.Receipt != stopped.Receipt {
			t.Fatal("exact replay changed uncertain receipt", assembled, replay, e)
		}
	}
	if final, e := f.repo.Operation(ctx, f.account, q.OperationID); e != nil || final.Receipt != stopped.Receipt || sender.count() != 1 {
		t.Fatal("uncertain state changed after worker stop", final.Receipt, e, sender.count())
	}
}
