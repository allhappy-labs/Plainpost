package clientapi

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// scriptedLiveMail answers each submission with the next scripted result;
// accepted submissions are recorded as sent.
type scriptedLiveMail struct {
	mu      sync.Mutex
	script  []error
	sent    int
	attempt int
}

func (m *scriptedLiveMail) Submit(ctx context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, _ calendar.MailSubmission) (provider.OperationOutcome, error) {
	if e := calendar.CheckDispatchFence(ctx); e != nil {
		return provider.OperationOutcome{}, e
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.attempt++
	if len(m.script) > 0 {
		next := m.script[0]
		m.script = m.script[1:]
		if next != nil {
			return provider.OperationOutcome{}, next
		}
	}
	m.sent++
	return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyMissing}, nil
}

// A disconnect settles every retained response: a step that may have started
// becomes uncertain, an undispatched step fails with code "disconnected". A
// never-sent response can be sent once after reconnecting; an uncertain send is
// never repeated.
func TestCalendarLiveDisconnectSettlesRetainedResponses(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		script               []error
		crash                string
		calendarAfter        calendar.StepState
		deliveryAfter        calendar.StepState
		wantCalendar         calendar.StepState
		wantDelivery         calendar.StepState
		code                 string
		sendsAfterReconnect  int
		sameOperationDeduped bool
	}{
		{name: "calendar-in-flight", crash: "after_provider", calendarAfter: "in_flight", deliveryAfter: "pending", wantCalendar: "uncertain", wantDelivery: "failed", code: "disconnected", sendsAfterReconnect: 1},
		{name: "delivery-pending", script: []error{provider.NewError(provider.TagUnavailable, provider.RetrySafe, time.Hour, nil)}, calendarAfter: "confirmed", deliveryAfter: "pending", wantCalendar: "confirmed", wantDelivery: "failed", code: "disconnected", sendsAfterReconnect: 1},
		{name: "delivery-uncertain", script: []error{errors.New("connection reset after DATA")}, calendarAfter: "confirmed", deliveryAfter: "uncertain", wantCalendar: "confirmed", wantDelivery: "uncertain", code: "acceptance_unknown", sendsAfterReconnect: 0, sameOperationDeduped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newInvitationLifetime(t, responseICS, 14)
			ctx := context.Background()
			l.deliver(t, "settle-"+tc.name, "host@example.test", "me@example.test", strings.Replace(responseICS, "VERSION:2.0\r\n", "VERSION:2.0\r\nMETHOD:REQUEST\r\n", 1))
			invitations := l.read(t, "settle-"+tc.name)
			if len(invitations) != 1 || invitations[0].State != "actionable" {
				t.Fatalf("invitation = %+v", invitations)
			}
			inv := invitations[0]
			status := calendar.Participation("accepted")
			first := calendar.Command{OperationID: "before-" + tc.name, Connection: l.conn.ID, Generation: 1, Event: inv.Event, Invitation: inv.ID, Revision: inv.Revision, Scope: "occurrence", Response: &status}
			if _, err := l.service.SubmitCalendar(ctx, l.principal, CalendarCommandRequest{Command: first}); err != nil {
				t.Fatal(err)
			}
			sender := &scriptedLiveMail{script: tc.script}
			worker := l.worker(sender, time.Now())
			if tc.crash != "" {
				worker.Checkpoint = func(at string) error {
					if at == tc.crash {
						return errors.New("injected process stop")
					}
					return nil
				}
			}
			_ = worker.RunOnce(ctx)
			before, err := l.repo.Operation(ctx, l.account, first.OperationID)
			if err != nil || before.Receipt.Calendar != tc.calendarAfter || before.Receipt.Delivery != tc.deliveryAfter {
				t.Fatalf("receipt before disconnect = %+v, %v", before.Receipt, err)
			}
			if err := l.repo.Disconnect(ctx, l.account, l.conn.ID, 1); err != nil {
				t.Fatal(err)
			}
			settled, err := l.repo.Operation(ctx, l.account, first.OperationID)
			if err != nil || settled.Receipt.Calendar != tc.wantCalendar || settled.Receipt.Delivery != tc.wantDelivery || settled.Receipt.Code != tc.code {
				t.Fatalf("retained receipt after disconnect = %+v, %v", settled.Receipt, err)
			}
			// Nothing retained is claimable again.
			for i := 1; i <= 2; i++ {
				if err := l.worker(sender, time.Now().Add(time.Duration(i)*time.Hour)).RunOnce(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if again, _ := l.repo.Operation(ctx, l.account, first.OperationID); again.Receipt != settled.Receipt {
				t.Fatalf("settled receipt progressed: %+v", again.Receipt)
			}
			sentBefore := sender.sent
			// Reconnect: a new connection over the same calendar and identity.
			next := l.conn
			next.ID, next.Generation = "10000000-0000-4000-8000-0000000000a9", 1
			col := calendar.Collection{ID: "settle-cal-2", Connection: next.ID, ProviderID: l.col.ProviderID, Writable: true}
			if err := l.repo.PutConnection(ctx, next, 0); err != nil {
				t.Fatal(err)
			}
			if err := l.repo.PutCollections(ctx, l.account, next.ID, 1, []calendar.Collection{col}); err != nil {
				t.Fatal(err)
			}
			source := l.provider.resources[l.source.ProviderID]
			source.Connection, source.Calendar = next.ID, col.ID
			if err := l.repo.PublishProjection(ctx, l.account, next.ID, 1, col.ID, "", &calendar.Batch{Complete: true, Reset: true, Resources: []calendar.Resource{source}, Checkpoint: "reconnected"}, time.Now(), nil); err != nil {
				t.Fatal(err)
			}
			again := first
			again.OperationID, again.Connection = "after-"+tc.name, next.ID
			if current := l.read(t, "settle-"+tc.name); len(current) == 1 {
				again.Event, again.Revision = current[0].Event, current[0].Revision
			}
			result, err := l.service.SubmitCalendar(ctx, l.principal, CalendarCommandRequest{Command: again})
			if err != nil {
				t.Fatalf("response after reconnect: %v", err)
			}
			if deduped := result.Receipt.OperationID == first.OperationID; deduped != tc.sameOperationDeduped {
				t.Fatalf("response after reconnect deduped=%v, want %v: %+v", deduped, tc.sameOperationDeduped, result.Receipt)
			}
			for i := 3; i <= 5; i++ {
				if err := l.worker(sender, time.Now().Add(time.Duration(i)*time.Hour)).RunOnce(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if got := sender.sent - sentBefore; got != tc.sendsAfterReconnect {
				t.Fatalf("sends after reconnect = %d, want %d", got, tc.sendsAfterReconnect)
			}
			if !tc.sameOperationDeduped {
				final, err := l.repo.Operation(ctx, l.account, again.OperationID)
				if err != nil || final.Receipt.Delivery != "confirmed" {
					t.Fatalf("new response after reconnect = %+v, %v", final.Receipt, err)
				}
			}
		})
	}
}
